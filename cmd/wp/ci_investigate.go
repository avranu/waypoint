package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"git.jmann.me/claude/waypoint/internal/verifyloop"
	"git.jmann.me/claude/waypoint/internal/verifyloop/prfleet"
	"git.jmann.me/claude/waypoint/internal/verifyloop/requests"
)

// Test seams for verify-loop CLI commands.
var (
	ciInvestigateOrigin  = originRepo
	verifyLoopRunHook    func(ctx context.Context, opts verifyLoopRunRequest) error
	verifyLoopDetachHook func(bin string, args, env []string, stateDir string) (int, error)
)

type verifyLoopRunRequest struct {
	Adapter              verifyloop.Adapter
	Config               verifyloop.Config
	Mode                 string // run | stage0-only | cross-verify-only | status | report | dashboard | apply
	AttachDashboard      bool
	Fresh                bool
	Detach               bool
	DetachSubcommand     []string
	DetachArgs           []string
	StatusCommandPrefix  string
	IncludeDeterministic bool
	IncludeVerified      bool
	Stdout               io.Writer
	Stderr               io.Writer
}

func cmdCIInvestigate(c *cli, args []string) error {
	fsFlags := c.flags()
	runMode := fsFlags.Bool("run", false, "run full multi-stage verified loop (Qwen4 -> Adversarial Qwen4 -> Free Cross-Family in :ro Docker sandbox)")
	stage0Only := fsFlags.Bool("stage0-only", false, "run deterministic Stage 0 sweep only (0 LLM tokens; default when no mode flag is set)")
	crossVerifyOnly := fsFlags.Bool("cross-verify-only", false, "re-run only Stage 3 cross-family verification for pending_cross_verify items")
	statusMode := fsFlags.Bool("status", false, "print live progress JSON for the scoped state dir")
	reportMode := fsFlags.Bool("report", false, "regenerate REPORT.md and fleet-summary.json from persisted state")
	dashboardOnly := fsFlags.Bool("dashboard-only", false, "run standalone read-only live HTML status dashboard")
	dashboard := fsFlags.Bool("dashboard", false, "serve read-only live HTML status dashboard alongside --run (or standalone if no other mode flag is set)")

	var repos []string
	fsFlags.Var(&funcFlag{set: func(v string) error {
		for _, part := range strings.Split(v, ",") {
			if p := strings.TrimSpace(part); p != "" {
				repos = append(repos, p)
			}
		}
		return nil
	}}, "repo", "only repo `OWNER/NAME` (repeatable or comma-separated; default: this checkout's repo)")
	all := fsFlags.Bool("all", false, "every open PR across all repos")
	short(fsFlags, "A", "all")
	project := fsFlags.String("project", "", "only project `KEY`")
	short(fsFlags, "p", "project")
	stateDir := fsFlags.String("state-dir", "", "override resumable state directory `DIR`")

	limit := fsFlags.Int("limit", 0, "process at most `N` PRs in this run (0 = all)")
	fresh := fsFlags.Bool("fresh", false, "reset scoped state dir under state.lock before starting")
	detach := fsFlags.Bool("detach", false, "spawn detached background worker and print PID/log/report/status JSON")
	deep := fsFlags.Bool("deep", false, "disable Stage 0 deterministic short-circuits (send every PR through LLM stages)")
	noFetch := fsFlags.Bool("no-fetch", false, "skip git fetch origin during Stage 0 local git plumbing")
	sandbox := fsFlags.String("sandbox", "", "worker sandbox `MODE`: docker (default) or host (requires --allow-unsafe-host)")
	allowUnsafeHost := fsFlags.Bool("allow-unsafe-host", false, "explicitly permit --sandbox host (no Docker isolation)")
	allowGoFallback := fsFlags.Bool("allow-go-fallback", false, "allow opt-in fallback to OpenCode Go models if free-tier quota exhausts")
	dashHost := fsFlags.String("dashboard-host", "", "bind `HOST` for --dashboard (default 127.0.0.1)")
	dashPort := fsFlags.Int("dashboard-port", 0, "port for --dashboard (default 21580)")

	pos, err := c.parse(fsFlags, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return c.usage("unexpected %q", joinArgs(pos))
	}

	mode, attachDashboard, err := pickVerifyLoopMode(c, *runMode, *stage0Only, *crossVerifyOnly, *statusMode, *reportMode, *dashboardOnly, *dashboard, false)
	if err != nil {
		return err
	}
	if err := validateVerifyLoopCommonFlags(c, mode, *limit, *dashPort, *fresh, *sandbox, *allowUnsafeHost); err != nil {
		return err
	}

	adapter := prfleet.New()
	scopeRepos := repos
	scopeAll := *all
	scopeProject := strings.TrimSpace(*project)
	scopeStateDir := strings.TrimSpace(*stateDir)
	if len(scopeRepos) == 0 && !scopeAll && scopeProject == "" && scopeStateDir == "" {
		if cwdRepo := ciInvestigateOrigin("."); cwdRepo != "" {
			scopeRepos = []string{cwdRepo}
		} else {
			scopeAll = true
		}
	}

	adapterOpts := verifyloop.AdapterOpts{
		Repos:    scopeRepos,
		Project:  scopeProject,
		AllRepos: scopeAll,
		NoFetch:  *noFetch,
		Deep:     *deep,
		Fresh:    *fresh,
	}
	dryRun := true
	cfg := verifyloop.BuildConfig(verifyloop.ConfigOptions{
		Adapter:         adapter.Name(),
		AdapterOpts:     adapterOpts,
		StateDir:        scopeStateDir,
		StateDirSlug:    adapter.StateDirSlug(adapterOpts),
		Limit:           *limit,
		SandboxMode:     *sandbox,
		AllowUnsafeHost: *allowUnsafeHost,
		AllowGoFallback: *allowGoFallback,
		DryRun:          &dryRun,
		DashboardHost:   strings.TrimSpace(*dashHost),
		DashboardPort:   *dashPort,
		Env:             buildVerifyLoopEnv(c, os.Environ()),
	})

	req := verifyLoopRunRequest{
		Adapter:             adapter,
		Config:              cfg,
		Mode:                mode,
		AttachDashboard:     attachDashboard,
		Fresh:               *fresh,
		Detach:              *detach,
		DetachSubcommand:    []string{"ci", "investigate"},
		DetachArgs:          buildDetachedChildFlags(mode, attachDashboard, cfg, scopeRepos, scopeAll, scopeProject, *deep, *noFetch, false, false),
		StatusCommandPrefix: "wp ci investigate",
		Stdout:              c.out,
		Stderr:              c.err,
	}
	if verifyLoopRunHook != nil {
		return verifyLoopRunHook(context.Background(), req)
	}
	return executeVerifyLoop(context.Background(), req)
}

func cmdRequestTriage(c *cli, args []string) error {
	fsFlags := c.flags()
	runMode := fsFlags.Bool("run", false, "run full multi-stage verified triage loop (Qwen4 -> Adversarial Qwen4 -> Free Cross-Family in :ro Docker sandbox)")
	stage0Only := fsFlags.Bool("stage0-only", false, "run deterministic Stage 0 sweep only (0 LLM tokens; default when no mode flag is set)")
	crossVerifyOnly := fsFlags.Bool("cross-verify-only", false, "re-run only Stage 3 cross-family verification for pending_cross_verify items")
	statusMode := fsFlags.Bool("status", false, "print live progress JSON for the state dir")
	reportMode := fsFlags.Bool("report", false, "regenerate REPORT.md and apply-actions.sh from persisted state")
	dashboardOnly := fsFlags.Bool("dashboard-only", false, "run standalone read-only live HTML status dashboard")
	dashboard := fsFlags.Bool("dashboard", false, "serve read-only live HTML status dashboard alongside --run (or standalone if no other mode flag is set)")
	applyActions := fsFlags.Bool("apply-actions", false, "explicitly execute guarded dismissals with live TOCTOU/safety checks")
	applyDismiss := fsFlags.Bool("apply-dismiss", false, "alias for --apply-actions")
	detOnly := fsFlags.Bool("deterministic-only", false, "with --apply-actions, only apply deterministic Stage 0 dismissals")

	stateDir := fsFlags.String("state-dir", "", "override resumable state directory `DIR`")
	limit := fsFlags.Int("limit", 0, "process at most `N` requests in this run (0 = all)")
	fresh := fsFlags.Bool("fresh", false, "reset state dir under state.lock before starting")
	detach := fsFlags.Bool("detach", false, "spawn detached background worker and print PID/log/report/status JSON")
	sandbox := fsFlags.String("sandbox", "", "worker sandbox `MODE`: docker (default) or host (requires --allow-unsafe-host)")
	allowUnsafeHost := fsFlags.Bool("allow-unsafe-host", false, "explicitly permit --sandbox host (no Docker isolation)")
	allowGoFallback := fsFlags.Bool("allow-go-fallback", false, "allow opt-in fallback to OpenCode Go models if free-tier quota exhausts")
	dashHost := fsFlags.String("dashboard-host", "", "bind `HOST` for --dashboard (default 127.0.0.1)")
	dashPort := fsFlags.Int("dashboard-port", 0, "port for --dashboard (default 21580)")

	pos, err := c.parse(fsFlags, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return c.usage("unexpected %q", joinArgs(pos))
	}

	applyMode := *applyActions || *applyDismiss
	mode, attachDashboard, err := pickVerifyLoopMode(c, *runMode, *stage0Only, *crossVerifyOnly, *statusMode, *reportMode, *dashboardOnly, *dashboard, applyMode)
	if err != nil {
		return err
	}
	if err := validateVerifyLoopCommonFlags(c, mode, *limit, *dashPort, *fresh, *sandbox, *allowUnsafeHost); err != nil {
		return err
	}

	adapter := requests.New()
	dryRun := mode != "apply"
	cfg := verifyloop.BuildConfig(verifyloop.ConfigOptions{
		Adapter:         adapter.Name(),
		AdapterOpts:     verifyloop.AdapterOpts{Fresh: *fresh},
		StateDir:        strings.TrimSpace(*stateDir),
		Limit:           *limit,
		SandboxMode:     *sandbox,
		AllowUnsafeHost: *allowUnsafeHost,
		AllowGoFallback: *allowGoFallback,
		DryRun:          &dryRun,
		DashboardHost:   strings.TrimSpace(*dashHost),
		DashboardPort:   *dashPort,
		Env:             buildVerifyLoopEnv(c, os.Environ()),
	})

	req := verifyLoopRunRequest{
		Adapter:              adapter,
		Config:               cfg,
		Mode:                 mode,
		AttachDashboard:      attachDashboard,
		Fresh:                *fresh,
		Detach:               *detach,
		DetachSubcommand:     []string{"request", "triage"},
		DetachArgs:           buildDetachedChildFlags(mode, attachDashboard, cfg, nil, false, "", false, false, applyMode, *detOnly),
		StatusCommandPrefix:  "wp request triage",
		IncludeDeterministic: true,
		IncludeVerified:      !*detOnly,
		Stdout:               c.out,
		Stderr:               c.err,
	}
	if verifyLoopRunHook != nil {
		return verifyLoopRunHook(context.Background(), req)
	}
	return executeVerifyLoop(context.Background(), req)
}

func pickVerifyLoopMode(c *cli, runMode, stage0Only, crossVerifyOnly, statusMode, reportMode, dashboardOnly, dashboard, applyMode bool) (mode string, attachDashboard bool, err error) {
	var modes []string
	if runMode {
		modes = append(modes, "run")
	}
	if stage0Only {
		modes = append(modes, "stage0-only")
	}
	if crossVerifyOnly {
		modes = append(modes, "cross-verify-only")
	}
	if statusMode {
		modes = append(modes, "status")
	}
	if reportMode {
		modes = append(modes, "report")
	}
	if dashboardOnly {
		modes = append(modes, "dashboard")
	}
	if applyMode {
		modes = append(modes, "apply")
	}
	if len(modes) > 1 {
		labeled := make([]string, len(modes))
		for i, m := range modes {
			switch m {
			case "dashboard":
				labeled[i] = "--dashboard-only"
			case "apply":
				labeled[i] = "--apply-actions"
			default:
				labeled[i] = "--" + m
			}
		}
		return "", false, c.usage("choose only one mode (%s)", strings.Join(labeled, ", "))
	}
	if len(modes) == 1 {
		if dashboard && modes[0] != "dashboard" {
			// Only attach dashboard to execution modes (run/stage0-only/cross-verify-only); reject ambiguous status/report/apply+--dashboard (fixes #13225).
			if modes[0] != "run" && modes[0] != "stage0-only" && modes[0] != "cross-verify-only" {
				return "", false, c.usage("--dashboard cannot be combined with --%s (use --dashboard-only or attach to --run)", modes[0])
			}
			attachDashboard = true
		}
		return modes[0], attachDashboard, nil
	}
	if dashboard {
		return "dashboard", false, nil
	}
	return "stage0-only", false, nil
}

func validateVerifyLoopCommonFlags(c *cli, mode string, limit, dashPort int, fresh bool, sandbox string, allowUnsafeHost bool) error {
	if limit < 0 {
		return c.usage("--limit must be >= 0")
	}
	if dashPort < 0 || dashPort > 65535 {
		return c.usage("--dashboard-port must be between 0 and 65535")
	}
	if fresh && mode == "cross-verify-only" {
		return c.usage("--fresh cannot be combined with --cross-verify-only (would wipe deferred Stage 3 items)")
	}
	if sandbox != "" && sandbox != verifyloop.SandboxModeDocker && sandbox != verifyloop.SandboxModeHost {
		return c.usage("--sandbox must be %q or %q, got %q", verifyloop.SandboxModeDocker, verifyloop.SandboxModeHost, sandbox)
	}
	if sandbox == verifyloop.SandboxModeHost && !allowUnsafeHost {
		return c.usage("--sandbox host requires --allow-unsafe-host")
	}
	return nil
}

func buildDetachedChildFlags(mode string, attachDash bool, cfg verifyloop.Config, repos []string, all bool, project string, deep, noFetch, applyMode, detOnly bool) []string {
	var args []string
	switch mode {
	case "run":
		args = append(args, "--run")
	case "stage0-only":
		args = append(args, "--stage0-only")
	case "cross-verify-only":
		args = append(args, "--cross-verify-only")
	case "dashboard":
		args = append(args, "--dashboard-only")
	case "apply":
		args = append(args, "--apply-actions")
	}
	if len(repos) > 0 {
		args = append(args, "--repo", strings.Join(repos, ","))
	} else if all {
		args = append(args, "--all")
	} else if project != "" {
		args = append(args, "--project", project)
	}
	if cfg.StateDir != "" {
		args = append(args, "--state-dir", cfg.StateDir)
	}
	if cfg.Limit > 0 {
		args = append(args, "--limit", strconv.Itoa(cfg.Limit))
	}
	if deep {
		args = append(args, "--deep")
	}
	if noFetch {
		args = append(args, "--no-fetch")
	}
	if cfg.SandboxMode != "" && cfg.SandboxMode != verifyloop.SandboxModeDocker {
		args = append(args, "--sandbox", cfg.SandboxMode)
	}
	if cfg.AllowUnsafeHost {
		args = append(args, "--allow-unsafe-host")
	}
	if cfg.AllowGoFallback {
		args = append(args, "--allow-go-fallback")
	}
	if attachDash {
		args = append(args, "--dashboard")
	}
	if cfg.DashboardHost != "" && cfg.DashboardHost != verifyloop.DefaultDashboardHost {
		args = append(args, "--dashboard-host", cfg.DashboardHost)
	}
	if cfg.DashboardPort > 0 && cfg.DashboardPort != verifyloop.DefaultDashboardPort {
		args = append(args, "--dashboard-port", strconv.Itoa(cfg.DashboardPort))
	}
	if applyMode && detOnly {
		args = append(args, "--deterministic-only")
	}
	return args
}

func buildVerifyLoopEnv(c *cli, base []string) []string {
	overrides := map[string]string{
		"WP_CI_INVESTIGATE": "1",
	}
	if s := c.server(); s != "" {
		overrides["WAYPOINT_SERVER"] = s
	}
	if t := c.token(); t != "" {
		overrides["WAYPOINT_TOKEN"] = t
	}
	if c.dir != "" {
		overrides["WAYPOINT_CONFIG_DIR"] = c.dir
	}

	out := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		if k, _, ok := strings.Cut(entry, "="); ok {
			if _, drop := overrides[k]; drop {
				continue
			}
		}
		out = append(out, entry)
	}
	keys := make([]string, 0, len(overrides))
	for k := range overrides {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out = append(out, k+"="+overrides[k])
	}
	return out
}

func spawnDetachedWorker(bin string, args, env []string, stateDir string) (int, error) {
	if err := os.MkdirAll(stateDir, 0o750); err != nil {
		return 0, err
	}
	logPath := filepath.Join(stateDir, "worker.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600) // #nosec G304 -- worker log in stateDir
	if err != nil {
		return 0, err
	}
	defer func() { _ = logFile.Close() }()

	cmd := exec.Command(bin, args...) // #nosec G204 -- re-execing our own wp binary with validated flags
	cmd.Env = env
	cmd.Stdin = nil
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = detachedProc()
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	pid := cmd.Process.Pid
	_ = os.WriteFile(filepath.Join(stateDir, "worker.pid"), []byte(strconv.Itoa(pid)+"\n"), 0o600)
	_ = cmd.Process.Release()
	return pid, nil
}

func executeVerifyLoop(ctx context.Context, req verifyLoopRunRequest) error {
	cfg := req.Config
	adapter := req.Adapter
	out := req.Stdout
	if out == nil {
		out = os.Stdout
	}

	if req.Detach && (req.Mode == "run" || req.Mode == "stage0-only" || req.Mode == "cross-verify-only" || req.Mode == "dashboard") {
		if err := os.MkdirAll(cfg.StateDir, 0o750); err != nil {
			return err
		}
		// Reset BEFORE spawning so worker.log created for the child is never unlinked (fixes #13267).
		if req.Fresh && (req.Mode == "run" || req.Mode == "stage0-only") {
			if err := verifyloop.ResetStateDirForFreshRun(cfg.StateDir); err != nil {
				return err
			}
		} else if req.Mode != "dashboard" {
			// Fail fast if another worker already holds the lock.
			probeUnlock, err := verifyloop.AcquireStateLock(cfg.StateDir)
			if err != nil {
				return err
			}
			probeUnlock()
		}

		exe, err := os.Executable()
		if err != nil {
			return fmt.Errorf("locate wp executable for --detach: %w", err)
		}
		childArgs := append(append([]string{}, req.DetachSubcommand...), req.DetachArgs...)
		spawnFn := spawnDetachedWorker
		if verifyLoopDetachHook != nil {
			spawnFn = verifyLoopDetachHook
		}
		pid, err := spawnFn(exe, childArgs, cfg.Env, cfg.StateDir)
		if err != nil {
			return err
		}
		summaryFile := "verify-summary.json"
		if adapter.Name() == "pr-fleet" {
			summaryFile = "fleet-summary.json"
		}
		payload := map[string]any{
			"detached":      true,
			"pid":           pid,
			"adapter":       adapter.Name(),
			"mode":          req.Mode,
			"stateDir":      cfg.StateDir,
			"logFile":       filepath.Join(cfg.StateDir, "worker.log"),
			"reportPath":    filepath.Join(cfg.StateDir, "REPORT.md"),
			"summaryPath":   filepath.Join(cfg.StateDir, summaryFile),
			"statusCommand": fmt.Sprintf("%s --state-dir %s --status", req.StatusCommandPrefix, cfg.StateDir),
		}
		return writeIndentedJSON(out, payload)
	}

	if req.Fresh && (req.Mode == "run" || req.Mode == "stage0-only") {
		if err := verifyloop.ResetStateDirForFreshRun(cfg.StateDir); err != nil {
			return err
		}
	}

	switch req.Mode {
	case "status":
		state, err := verifyloop.LoadState(cfg.StateDir, adapter.Name())
		if err != nil {
			return err
		}
		if beat := verifyloop.LoadHeartbeat(cfg.StateDir); beat != nil {
			state.Heartbeat = beat
		}
		summary := verifyloop.SummarizeState(state, adapter.KnownBuckets(), adapter.InProgressBuckets())
		return writeIndentedJSON(out, summary)

	case "report":
		state, err := verifyloop.LoadState(cfg.StateDir, adapter.Name())
		if err != nil {
			return err
		}
		if _, err := verifyloop.WriteReports(cfg, adapter, state); err != nil {
			return err
		}
		var extras []string
		if _, err := os.Stat(filepath.Join(cfg.StateDir, "fleet-summary.json")); err == nil {
			extras = append(extras, "fleet-summary.json")
		}
		if _, err := os.Stat(filepath.Join(cfg.StateDir, "apply-actions.sh")); err == nil {
			extras = append(extras, "apply-actions.sh")
		}
		suffix := ""
		if len(extras) > 0 {
			suffix = " and " + strings.Join(extras, ", ")
		}
		_, _ = fmt.Fprintf(out, "Wrote %s%s\n", filepath.Join(cfg.StateDir, "REPORT.md"), suffix)
		return nil

	case "dashboard":
		srv, err := startAdapterDashboard(adapter, cfg)
		if err != nil {
			return err
		}
		defer func() { _ = srv.Close() }()
		_, _ = fmt.Fprintf(out, "Dashboard listening on http://%s\n", srv.Addr)
		sigCh := make(chan os.Signal, 2)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		defer signal.Stop(sigCh)
		select {
		case <-ctx.Done():
		case <-sigCh:
		}
		return nil

	case "apply":
		var eligible []string
		if aa, ok := adapter.(verifyloop.ActionAdapter); ok {
			eligible = aa.ApplyEligibleBuckets(req.IncludeDeterministic, req.IncludeVerified)
		}
		res, err := verifyloop.ApplyAdapterActions(ctx, verifyloop.ApplyActionsOptions{
			Config:          cfg,
			Adapter:         adapter,
			EligibleBuckets: eligible,
			Limit:           cfg.Limit,
			Log:             func(msg string) { _, _ = fmt.Fprintln(out, msg) },
		})
		if err != nil {
			return err
		}
		return writeIndentedJSON(out, res)
	}

	var dashSrv *verifyloop.DashboardServer
	if req.AttachDashboard {
		var err error
		dashSrv, err = startAdapterDashboard(adapter, cfg)
		if err != nil {
			return err
		}
		defer func() { _ = dashSrv.Close() }()
		_, _ = fmt.Fprintf(out, "[dashboard] Listening on http://%s\n", dashSrv.Addr)
	}

	var onlyStages []string
	if req.Mode == "cross-verify-only" {
		onlyStages = adapter.ResumeStageIDs()
	}
	res, err := verifyloop.RunVerifyLoop(ctx, verifyloop.RunLoopOptions{
		Config:       cfg,
		Adapter:      adapter,
		Stage0Only:   req.Mode == "stage0-only",
		OnlyStageIDs: onlyStages,
		Log:          func(msg string) { _, _ = fmt.Fprintln(out, msg) },
	})
	if err != nil {
		return err
	}

	payload := map[string]any{
		"adapter":        res.Summary.Adapter,
		"status":         res.Summary.Status,
		"outerPass":      res.Summary.OuterPass,
		"total":          res.Summary.Total,
		"done":           res.Summary.Done,
		"counts":         res.Summary.Counts,
		"stage0RuleHits": res.Summary.Stage0RuleHits,
		"updatedAt":      res.Summary.UpdatedAt,
		"heartbeat":      res.Summary.Heartbeat,
		"stateDir":       cfg.StateDir,
		"reportPath":     filepath.Join(cfg.StateDir, "REPORT.md"),
	}
	fleetSumPath := filepath.Join(cfg.StateDir, "fleet-summary.json")
	if _, err := os.Stat(fleetSumPath); err == nil {
		payload["fleetSummaryPath"] = fleetSumPath
	}
	return writeIndentedJSON(out, payload)
}

func startAdapterDashboard(adapter verifyloop.Adapter, cfg verifyloop.Config) (*verifyloop.DashboardServer, error) {
	stages := adapter.Stages()
	stageIDs := make([]string, len(stages))
	for i, s := range stages {
		stageIDs[i] = s.ID
	}
	return verifyloop.StartDashboardServer(verifyloop.DashboardOptions{
		StateDir:          cfg.StateDir,
		AdapterName:       adapter.Name(),
		KnownBuckets:      adapter.KnownBuckets(),
		InProgressBuckets: adapter.InProgressBuckets(),
		StageIDs:          stageIDs,
		SummarizeStage0:   adapter.SummarizeStage0ForDashboard,
		BucketTones:       adapter.BucketTones(),
		Host:              cfg.DashboardHost,
		Port:              cfg.DashboardPort,
	})
}

func writeIndentedJSON(w io.Writer, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	_, err = w.Write(append(b, '\n'))
	return err
}
