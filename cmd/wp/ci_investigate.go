package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	verifyloop "git.jmann.me/claude/waypoint/tools/verify-loop"
)

// Test seams for cmdCIInvestigate.
var (
	ciInvestigateLookPath = exec.LookPath
	ciInvestigateOrigin   = originRepo
	ciInvestigateRun      = runCIInvestigateCmd
)

func runCIInvestigateCmd(nodeBin string, argv, env []string, stdout, stderr io.Writer) error {
	cmd := exec.Command(nodeBin, argv...) // #nosec G204 -- node binary from PATH and our own cli.mjs with validated flags
	cmd.Env = env
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			if ee.ExitCode() > 0 {
				return exitCode(ee.ExitCode())
			}
			if sigCode, ok := ciInvestigateSignalExitCode(ee); ok {
				return exitCode(sigCode)
			}
		}
		return err
	}
	return nil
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

	modeFlag, attachDashboard, err := pickCIInvestigateMode(c, *runMode, *stage0Only, *crossVerifyOnly, *statusMode, *reportMode, *dashboardOnly, *dashboard)
	if err != nil {
		return err
	}
	if *limit < 0 {
		return c.usage("--limit must be >= 0")
	}
	if *dashPort < 0 || *dashPort > 65535 {
		return c.usage("--dashboard-port must be between 0 and 65535")
	}
	if *fresh && modeFlag != "--run" && modeFlag != "--stage0-only" {
		return c.usage("--fresh is only valid with --run or --stage0-only (got %s)", modeFlag)
	}
	if *sandbox != "" && *sandbox != "docker" && *sandbox != "host" {
		return c.usage("--sandbox must be \"docker\" or \"host\", got %q", *sandbox)
	}
	if *sandbox == "host" && !*allowUnsafeHost {
		return c.usage("--sandbox host requires --allow-unsafe-host")
	}

	nodeBin, err := ciInvestigateLookPath("node")
	if err != nil {
		return errors.New("wp ci investigate needs Node.js (node on PATH)")
	}
	runtimeDir, err := resolveVerifyLoopDir()
	if err != nil {
		return fmt.Errorf("prepare verify-loop runtime: %w", err)
	}
	cliScript := filepath.Join(runtimeDir, "cli.mjs")

	argv := buildCIInvestigateArgv(cliScript, ciInvestigateOpts{
		modeFlag:        modeFlag,
		repos:           repos,
		all:             *all,
		project:         strings.TrimSpace(*project),
		stateDir:        strings.TrimSpace(*stateDir),
		limit:           *limit,
		fresh:           *fresh,
		detach:          *detach,
		deep:            *deep,
		noFetch:         *noFetch,
		sandbox:         *sandbox,
		allowUnsafeHost: *allowUnsafeHost,
		allowGoFallback: *allowGoFallback,
		attachDashboard: attachDashboard,
		dashHost:        strings.TrimSpace(*dashHost),
		dashPort:        *dashPort,
		cwdRepo:         ciInvestigateOrigin("."),
	})
	env := buildCIInvestigateEnv(c, os.Environ())
	return ciInvestigateRun(nodeBin, argv, env, c.out, c.err)
}

type ciInvestigateOpts struct {
	modeFlag        string
	repos           []string
	all             bool
	project         string
	stateDir        string
	limit           int
	fresh           bool
	detach          bool
	deep            bool
	noFetch         bool
	sandbox         string
	allowUnsafeHost bool
	allowGoFallback bool
	attachDashboard bool
	dashHost        string
	dashPort        int
	cwdRepo         string
}

func pickCIInvestigateMode(c *cli, runMode, stage0Only, crossVerifyOnly, statusMode, reportMode, dashboardOnly, dashboard bool) (modeFlag string, attachDashboard bool, err error) {
	var modes []string
	if runMode {
		modes = append(modes, "--run")
	}
	if stage0Only {
		modes = append(modes, "--stage0-only")
	}
	if crossVerifyOnly {
		modes = append(modes, "--cross-verify-only")
	}
	if statusMode {
		modes = append(modes, "--status")
	}
	if reportMode {
		modes = append(modes, "--report")
	}
	if dashboardOnly {
		modes = append(modes, "--dashboard-only")
	}
	if len(modes) > 1 {
		return "", false, c.usage("choose only one mode (%s)", strings.Join(modes, ", "))
	}
	if len(modes) == 1 {
		if dashboard && modes[0] != "--dashboard-only" {
			attachDashboard = true
		}
		return modes[0], attachDashboard, nil
	}
	if dashboard {
		return "--dashboard-only", false, nil
	}
	return "--stage0-only", false, nil
}

func buildCIInvestigateArgv(cliScript string, o ciInvestigateOpts) []string {
	argv := []string{cliScript, "--adapter", "pr-fleet", o.modeFlag}
	readOnlyInspect := o.modeFlag == "--status" || o.modeFlag == "--report" || o.modeFlag == "--dashboard-only"
	switch {
	case len(o.repos) > 0:
		argv = append(argv, "--repo", strings.Join(o.repos, ","))
	case o.all:
		argv = append(argv, "--all")
	case o.project != "":
		argv = append(argv, "--project", o.project)
	case !readOnlyInspect || o.stateDir == "":
		if o.cwdRepo != "" {
			argv = append(argv, "--repo", o.cwdRepo)
		} else {
			argv = append(argv, "--all")
		}
	}
	if o.stateDir != "" {
		argv = append(argv, "--state-dir", o.stateDir)
	}
	if o.limit > 0 {
		argv = append(argv, "--limit", strconv.Itoa(o.limit))
	}
	if o.fresh {
		argv = append(argv, "--fresh")
	}
	if o.detach {
		argv = append(argv, "--detach")
	}
	if o.deep {
		argv = append(argv, "--deep")
	}
	if o.noFetch {
		argv = append(argv, "--no-fetch")
	}
	if o.sandbox != "" {
		argv = append(argv, "--sandbox", o.sandbox)
	}
	if o.allowUnsafeHost {
		argv = append(argv, "--allow-unsafe-host")
	}
	if o.allowGoFallback {
		argv = append(argv, "--allow-go-fallback")
	}
	if o.attachDashboard {
		argv = append(argv, "--dashboard")
	}
	if o.dashHost != "" {
		argv = append(argv, "--host", o.dashHost)
	}
	if o.dashPort > 0 {
		argv = append(argv, "--port", strconv.Itoa(o.dashPort))
	}
	return argv
}

func buildCIInvestigateEnv(c *cli, base []string) []string {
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
		k, _, ok := strings.Cut(entry, "=")
		if ok {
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

// resolveVerifyLoopDir locates tools/verify-loop: explicit env override first,
// else the pinned embedded runtime materialized into a content-hashed cache
// directory. Never auto-walks arbitrary ancestor directories (Audit #7611.2).
func resolveVerifyLoopDir() (string, error) {
	if envDir := strings.TrimSpace(os.Getenv("WAYPOINT_VERIFY_LOOP_DIR")); envDir != "" {
		absDir, err := filepath.Abs(envDir)
		if err != nil {
			return "", fmt.Errorf("WAYPOINT_VERIFY_LOOP_DIR=%q: %w", envDir, err)
		}
		if hasVerifyLoopRuntime(absDir) {
			return absDir, nil
		}
		return "", fmt.Errorf("WAYPOINT_VERIFY_LOOP_DIR=%q does not contain cli.mjs and adapters/pr-fleet.mjs", envDir)
	}
	cacheRoot, err := os.UserCacheDir()
	if err != nil || strings.TrimSpace(cacheRoot) == "" {
		cacheRoot = os.TempDir()
	}
	return materializeVerifyLoopRuntime(filepath.Join(cacheRoot, "wp-verify-loop", "runtime"))
}

func hasVerifyLoopRuntime(dir string) bool {
	if dir == "" {
		return false
	}
	root, err := os.OpenRoot(filepath.Clean(dir))
	if err != nil {
		return false
	}
	defer func() { _ = root.Close() }()
	for _, rel := range []string{"cli.mjs", filepath.Join("adapters", "pr-fleet.mjs")} {
		st, err := root.Stat(rel)
		if err != nil || st.IsDir() {
			return false
		}
	}
	return true
}

func materializeVerifyLoopRuntime(baseDir string) (string, error) {
	var paths []string
	if err := fs.WalkDir(verifyloop.Runtime, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			paths = append(paths, p)
		}
		return nil
	}); err != nil {
		return "", err
	}
	sort.Strings(paths)

	h := sha256.New()
	files := make(map[string][]byte, len(paths))
	for _, p := range paths {
		b, err := fs.ReadFile(verifyloop.Runtime, p)
		if err != nil {
			return "", err
		}
		files[p] = b
		_, _ = io.WriteString(h, p)
		_, _ = h.Write([]byte{0})
		_, _ = h.Write(b)
		_, _ = h.Write([]byte{0})
	}
	digest := hex.EncodeToString(h.Sum(nil))[:16]
	targetDir := filepath.Join(baseDir, digest)
	if hasVerifyLoopRuntime(targetDir) {
		return targetDir, nil
	}

	if err := os.MkdirAll(baseDir, 0o750); err != nil {
		return "", err
	}
	tmpDir, err := os.MkdirTemp(baseDir, "extract-*")
	if err != nil {
		return "", err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(tmpDir)
		}
	}()

	for _, p := range paths {
		dst := filepath.Join(tmpDir, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
			return "", err
		}
		if err := os.WriteFile(dst, files[p], 0o600); err != nil {
			return "", err
		}
	}

	if err := os.Rename(tmpDir, targetDir); err != nil {
		if hasVerifyLoopRuntime(targetDir) {
			return targetDir, nil
		}
		return "", err
	}
	cleanup = false
	return targetDir, nil
}
