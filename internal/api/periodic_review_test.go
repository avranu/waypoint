package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
)

func setupPeriodicReviewEnv(t *testing.T) (*client, *core.Service, *core.User, string) {
	t.Helper()
	ts, svc := setup(t)
	ctx := context.Background()
	link, err := svc.BootstrapInvite(ctx)
	if err != nil || link == nil {
		t.Fatalf("bootstrap invite: %v", err)
	}
	tok := link.URL[strings.LastIndex(link.URL, "/")+1:]
	jar, _ := cookiejar.New(nil)
	web := &client{t: t, base: ts.URL, http: &http.Client{Jar: jar}, web: true}
	if code := web.json("POST", "/api/v1/auth/invite/"+tok, map[string]any{
		"username": "robin", "email": "robin@example.com", "password": "correct horse battery",
	}, nil); code != 200 {
		t.Fatalf("accept invite: %d", code)
	}

	var proj struct {
		Key string `json:"key"`
	}
	if code := web.json("POST", "/api/v1/projects", map[string]any{"name": "Waypoint", "key": "WP"}, &proj); code != 200 {
		t.Fatalf("create project: %d", code)
	}

	var me core.User
	if code := web.json("GET", "/api/v1/me", nil, &me); code != 200 {
		t.Fatalf("get me: %d", code)
	}
	robinActor := &core.Actor{User: &me}

	// Attach a forge repo + online runner so TriggerPeriodicReview enqueues a live runner job.
	fKind, fURL, fName := "forgejo", "https://git.example.test", "Forgejo"
	f, err := svc.CreateForge(ctx, robinActor, core.ForgeInput{Kind: &fKind, BaseURL: &fURL, Name: &fName})
	if err != nil {
		t.Fatalf("create forge: %v", err)
	}
	if _, err := svc.AddProjectRepo(ctx, robinActor, "WP", f.ID, "robin/waypoint", false); err != nil {
		t.Fatalf("add project repo: %v", err)
	}
	if _, err := svc.RegisterRunner(ctx, robinActor, core.RunnerRegistration{
		Name: "review-box", Hostname: "review-box", OS: "linux", Arch: "amd64", Version: "test",
		Features: []string{core.FeatureAutopilot, core.FeatureUnreported},
		CLIs:     []core.RunnerCLI{{Name: "antigravity"}, {Name: "claude"}},
	}); err != nil {
		t.Fatalf("register runner: %v", err)
	}
	svc.Wait()
	return web, svc, &me, ts.URL
}

func TestPeriodicReviewEndpoints(t *testing.T) {
	web, _, _, _ := setupPeriodicReviewEnv(t)

	// 1. GET config returns defaults.
	var cfgView core.PeriodicReviewConfigView
	if code := web.json("GET", "/api/v1/projects/WP/periodic-reviews/config", nil, &cfgView); code != 200 {
		t.Fatalf("GET config: %d", code)
	}
	if cfgView.ProjectKey != "WP" || cfgView.Config.Enabled {
		t.Fatalf("unexpected default config view: %+v", cfgView)
	}
	if len(cfgView.Config.Checks) != 19 {
		t.Fatalf("expected 19 built-in checks, got %d", len(cfgView.Config.Checks))
	}
	if len(cfgView.Heartbeat) != 3 {
		t.Fatalf("expected 3 cadence heartbeats, got %d", len(cfgView.Heartbeat))
	}

	// 2. PUT config updates settings, toggles a check, and adds a custom check.
	cfg := cfgView.Config
	cfg.Enabled = true
	cfg.TimeZone = "America/Chicago"
	cfg.Daily.At = "06:45"
	cfg.Daily.WakeOnlyOnChange = true
	cfg.Checks[0].Enabled = false
	cfg.Checks = append(cfg.Checks, core.PeriodicReviewCheckConfig{
		ID:      "custom_deps",
		Title:   "Dependency drift",
		Cadence: core.PeriodicCadenceWeekly,
		Enabled: true,
		Prompt:  "Inspect outdated Go dependencies.",
	})

	var updated core.PeriodicReviewConfigView
	if code := web.json("PUT", "/api/v1/projects/WP/periodic-reviews/config", cfg, &updated); code != 200 {
		t.Fatalf("PUT config: %d", code)
	}
	if !updated.Config.Enabled || updated.Config.TimeZone != "America/Chicago" {
		t.Fatalf("config did not persist: %+v", updated.Config)
	}
	if updated.NextRuns[core.PeriodicCadenceDaily] == nil {
		t.Fatalf("expected computed next daily run when enabled")
	}
	if len(updated.Config.Checks) != 20 {
		t.Fatalf("expected 20 checks after adding custom check, got %d", len(updated.Config.Checks))
	}

	// Invalid config returns 400.
	badCfg := cfg
	badCfg.TimeZone = "Mars/Olympus_Mons"
	if code, _ := web.do("PUT", "/api/v1/projects/WP/periodic-reviews/config", badCfg); code != 400 {
		t.Fatalf("invalid timezone PUT = %d, want 400", code)
	}
	badModelCfg := cfg
	badModelCfg.Model.Model = "--exec=bad"
	if code, _ := web.do("PUT", "/api/v1/projects/WP/periodic-reviews/config", badModelCfg); code != 400 {
		t.Fatalf("invalid model PUT = %d, want 400", code)
	}
	badEffortCfg := cfg
	badEffortCfg.Model.Effort = "ultra"
	if code, _ := web.do("PUT", "/api/v1/projects/WP/periodic-reviews/config", badEffortCfg); code != 400 {
		t.Fatalf("invalid effort PUT = %d, want 400", code)
	}
	if code, _ := web.do("PUT", "/api/v1/projects/WP/periodic-reviews/config", `{"unknown_field":true}`); code != 400 {
		t.Fatalf("unknown field PUT = %d, want 400", code)
	}

	// 3. GET snapshot (JSON and text).
	var snap core.PeriodicHealthSnapshot
	if code := web.json("GET", "/api/v1/projects/WP/periodic-reviews/snapshot?days=14", nil, &snap); code != 200 {
		t.Fatalf("GET snapshot JSON: %d", code)
	}
	if snap.Snapshot.ProjectKey != "WP" || snap.Snapshot.WindowDays != 14 || snap.Markdown == "" {
		t.Fatalf("unexpected snapshot response: key=%q days=%d mdLen=%d", snap.Snapshot.ProjectKey, snap.Snapshot.WindowDays, len(snap.Markdown))
	}

	code, textBody := web.do("GET", "/api/v1/projects/WP/periodic-reviews/snapshot?days=7&format=text", nil)
	if code != 200 || !strings.Contains(string(textBody), "WP") {
		t.Fatalf("GET snapshot text: code=%d body=%q", code, string(textBody))
	}

	// 4. POST trigger manual run + invalid cadence rejected.
	if code, _ := web.do("POST", "/api/v1/projects/WP/periodic-reviews/runs", map[string]any{"cadence": "hourly"}); code != 400 {
		t.Fatalf("invalid cadence POST = %d, want 400", code)
	}
	var run core.PeriodicReviewRun
	if code := web.json("POST", "/api/v1/projects/WP/periodic-reviews/runs", map[string]any{"cadence": "daily"}, &run); code != 200 {
		t.Fatalf("POST trigger run: %d", code)
	}
	if run.ID <= 0 || run.ProjectKey != "WP" || run.Cadence != "daily" || run.Status != core.PeriodicStatusRunning {
		t.Fatalf("unexpected triggered run: %+v", run)
	}
	if run.Snapshot == nil || run.RunnerJobID == nil {
		t.Fatalf("expected snapshot and runner_job_id on triggered run: %+v", run)
	}
	// Duplicate concurrent trigger for same cadence rejected with 400.
	if code, _ := web.do("POST", "/api/v1/projects/WP/periodic-reviews/runs", map[string]any{"cadence": "daily"}); code != 400 {
		t.Fatalf("duplicate concurrent trigger POST = %d, want 400", code)
	}

	// 5. GET list runs (filtered by cadence).
	var runs []core.PeriodicReviewRunSummary
	if code := web.json("GET", "/api/v1/projects/WP/periodic-reviews/runs?cadence=daily&limit=10", nil, &runs); code != 200 {
		t.Fatalf("GET list runs: %d", code)
	}
	if len(runs) != 1 || runs[0].ID != run.ID {
		t.Fatalf("unexpected runs list: %+v", runs)
	}
	var weeklyRuns []core.PeriodicReviewRunSummary
	if code := web.json("GET", "/api/v1/projects/WP/periodic-reviews/runs?cadence=weekly", nil, &weeklyRuns); code != 200 || len(weeklyRuns) != 0 {
		t.Fatalf("expected 0 weekly runs, got code=%d len=%d", code, len(weeklyRuns))
	}

	// 6. GET single run by ID + error handling.
	var got core.PeriodicReviewRun
	if code := web.json("GET", fmt.Sprintf("/api/v1/periodic-reviews/runs/%d", run.ID), nil, &got); code != 200 {
		t.Fatalf("GET run by id: %d", code)
	}
	if got.ID != run.ID || got.PeriodKey != run.PeriodKey {
		t.Fatalf("GET run mismatch: got=%+v want=%+v", got, run)
	}
	if code, _ := web.do("GET", "/api/v1/periodic-reviews/runs/notanumber", nil); code != 400 {
		t.Fatalf("invalid run id = %d, want 400", code)
	}
	if code, _ := web.do("GET", "/api/v1/periodic-reviews/runs/999999", nil); code != 404 {
		t.Fatalf("missing run id = %d, want 404", code)
	}

	// 7. POST cancel run.
	var cancelled core.PeriodicReviewRun
	if code := web.json("POST", fmt.Sprintf("/api/v1/periodic-reviews/runs/%d/cancel", run.ID), nil, &cancelled); code != 200 {
		t.Fatalf("POST cancel run: %d", code)
	}
	if cancelled.Status != core.PeriodicStatusCancelled || cancelled.FinishedAt == nil {
		t.Fatalf("expected cancelled run with finished_at, got %+v", cancelled)
	}
}

func TestPeriodicReviewRolesAndTokenPermissions(t *testing.T) {
	web, svc, owner, base := setupPeriodicReviewEnv(t)
	ctx := context.Background()
	ownerActor := &core.Actor{User: owner}

	// Seed one active run so viewer/editor/token tests can read/cancel it.
	var seeded core.PeriodicReviewRun
	if code := web.json("POST", "/api/v1/projects/WP/periodic-reviews/runs", map[string]any{"cadence": "daily"}, &seeded); code != 200 {
		t.Fatalf("seed run: %d", code)
	}
	runPath := fmt.Sprintf("/api/v1/periodic-reviews/runs/%d", seeded.ID)

	// Create viewer and editor users on WP.
	viewerUser, err := svc.CreateUser(ctx, ownerActor, core.CreateUserInput{
		Username: "sam", Email: "sam@example.com", Password: "correct horse battery",
	})
	if err != nil {
		t.Fatalf("create viewer: %v", err)
	}
	editorUser, err := svc.CreateUser(ctx, ownerActor, core.CreateUserInput{
		Username: "alex", Email: "alex@example.com", Password: "correct horse battery",
	})
	if err != nil {
		t.Fatalf("create editor: %v", err)
	}
	if err := svc.SetMember(ctx, ownerActor, "WP", "sam", "viewer"); err != nil {
		t.Fatalf("add viewer: %v", err)
	}
	if err := svc.SetMember(ctx, ownerActor, "WP", "alex", "editor"); err != nil {
		t.Fatalf("add editor: %v", err)
	}

	viewerTok, _, err := svc.CreateToken(ctx, &core.Actor{User: viewerUser}, core.TokenSpec{Name: "sam-cli"})
	if err != nil {
		t.Fatalf("viewer token: %v", err)
	}
	editorTok, _, err := svc.CreateToken(ctx, &core.Actor{User: editorUser}, core.TokenSpec{Name: "alex-cli"})
	if err != nil {
		t.Fatalf("editor token: %v", err)
	}
	viewer := &client{t: t, base: base, http: http.DefaultClient, token: viewerTok}
	editor := &client{t: t, base: base, http: http.DefaultClient, token: editorTok}

	// Viewer: all GETs succeed; PUT config, POST trigger, POST cancel are 403.
	for _, p := range []string{
		"/api/v1/projects/WP/periodic-reviews/config",
		"/api/v1/projects/WP/periodic-reviews/snapshot",
		"/api/v1/projects/WP/periodic-reviews/runs",
		runPath,
	} {
		if code, b := viewer.do("GET", p, nil); code != 200 {
			t.Errorf("viewer GET %s = %d %s, want 200", p, code, b)
		}
	}
	if code, _ := viewer.do("PUT", "/api/v1/projects/WP/periodic-reviews/config", core.DefaultPeriodicReviewConfig()); code != 403 {
		t.Errorf("viewer PUT config = %d, want 403", code)
	}
	if code, _ := viewer.do("POST", "/api/v1/projects/WP/periodic-reviews/runs", map[string]any{"cadence": "daily"}); code != 403 {
		t.Errorf("viewer POST trigger = %d, want 403", code)
	}
	if code, _ := viewer.do("POST", runPath+"/cancel", nil); code != 403 {
		t.Errorf("viewer POST cancel = %d, want 403", code)
	}

	// Editor: cannot PUT config (owner-only), CAN trigger & cancel runs.
	if code, _ := editor.do("PUT", "/api/v1/projects/WP/periodic-reviews/config", core.DefaultPeriodicReviewConfig()); code != 403 {
		t.Errorf("editor PUT config = %d, want 403", code)
	}
	var edRun core.PeriodicReviewRun
	if code := editor.json("POST", "/api/v1/projects/WP/periodic-reviews/runs", map[string]any{"cadence": "weekly"}, &edRun); code != 200 {
		t.Fatalf("editor POST trigger = %d, want 200", code)
	}
	if code, b := editor.do("POST", fmt.Sprintf("/api/v1/periodic-reviews/runs/%d/cancel", edRun.ID), nil); code != 200 {
		t.Errorf("editor POST cancel = %d %s, want 200", code, b)
	}

	// Restricted read-only token (matches job token read permissions):
	// GET config/snapshot/runs/run succeed, mutations refused with 403.
	readOnlyTok, _, err := svc.CreateToken(ctx, ownerActor, core.TokenSpec{
		Name:        "agent-reader",
		Agent:       "google/gemini-4-neon",
		Permissions: []core.Permission{core.PermIssuesRead},
	})
	if err != nil {
		t.Fatalf("read-only token: %v", err)
	}
	agentReader := &client{t: t, base: base, http: http.DefaultClient, token: readOnlyTok}
	for _, p := range []string{
		"/api/v1/projects/WP/periodic-reviews/config",
		"/api/v1/projects/WP/periodic-reviews/snapshot?format=text",
		"/api/v1/projects/WP/periodic-reviews/runs",
		runPath,
	} {
		if code, b := agentReader.do("GET", p, nil); code != 200 {
			t.Errorf("PermIssuesRead token GET %s = %d %s, want 200", p, code, b)
		}
	}
	if code, b := agentReader.do("PUT", "/api/v1/projects/WP/periodic-reviews/config", core.DefaultPeriodicReviewConfig()); code != 403 || !strings.Contains(string(b), string(core.PermProjectsManage)) {
		t.Errorf("PermIssuesRead token PUT config = %d %s, want 403 naming %s", code, b, core.PermProjectsManage)
	}
	if code, b := agentReader.do("POST", "/api/v1/projects/WP/periodic-reviews/runs", map[string]any{"cadence": "daily"}); code != 403 || !strings.Contains(string(b), string(core.PermAutomationsManage)) {
		t.Errorf("PermIssuesRead token POST trigger = %d %s, want 403 naming %s", code, b, core.PermAutomationsManage)
	}
	if code, b := agentReader.do("POST", runPath+"/cancel", nil); code != 403 || !strings.Contains(string(b), string(core.PermAutomationsManage)) {
		t.Errorf("PermIssuesRead token POST cancel = %d %s, want 403 naming %s", code, b, core.PermAutomationsManage)
	}

	// Token with PermAutomationsManage can trigger and cancel, still cannot PUT config.
	autoTok, _, err := svc.CreateToken(ctx, ownerActor, core.TokenSpec{
		Name:        "auto-mgr",
		Permissions: []core.Permission{core.PermIssuesRead, core.PermAutomationsManage},
	})
	if err != nil {
		t.Fatalf("auto-mgr token: %v", err)
	}
	autoClient := &client{t: t, base: base, http: http.DefaultClient, token: autoTok}
	if code, b := autoClient.do("POST", runPath+"/cancel", nil); code != 200 {
		t.Errorf("PermAutomationsManage token POST cancel = %d %s, want 200", code, b)
	}
	if code, _ := autoClient.do("PUT", "/api/v1/projects/WP/periodic-reviews/config", core.DefaultPeriodicReviewConfig()); code != 403 {
		t.Errorf("PermAutomationsManage token PUT config = %d, want 403", code)
	}

	// Token with PermProjectsManage can PUT config.
	projTok, _, err := svc.CreateToken(ctx, ownerActor, core.TokenSpec{
		Name:        "proj-mgr",
		Permissions: []core.Permission{core.PermIssuesRead, core.PermProjectsManage},
	})
	if err != nil {
		t.Fatalf("proj-mgr token: %v", err)
	}
	projClient := &client{t: t, base: base, http: http.DefaultClient, token: projTok}
	if code, b := projClient.do("PUT", "/api/v1/projects/WP/periodic-reviews/config", core.DefaultPeriodicReviewConfig()); code != 200 {
		t.Errorf("PermProjectsManage token PUT config = %d %s, want 200", code, b)
	}
}
