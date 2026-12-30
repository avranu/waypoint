// Command waypoint runs the Waypoint server and its admin commands.
//
//	waypoint                        serve (default)
//	waypoint invite [--admin] [email]  print a signup link
//	waypoint reset-password <user>  print a password reset link
//	waypoint backup [flags] <file>  write a consistent copy of the database
//	waypoint healthcheck             exit 0 if the local server answers /healthz
//	waypoint version
//
// Configuration comes from the environment; see docs/DEPLOY.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"git.jmann.me/claude/waypoint/internal/api"
	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/db"
	"git.jmann.me/claude/waypoint/internal/tracing"
)

var version = "dev"

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// envBool reads a true/false setting (1, true, yes, on), case-insensitively.
func envBool(key string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "waypoint:", err)
		os.Exit(1)
	}
}

func newLogger() *slog.Logger {
	var lvl slog.Level
	if err := lvl.UnmarshalText([]byte(env("WAYPOINT_LOG_LEVEL", "info"))); err != nil {
		lvl = slog.LevelInfo
	}
	opts := &slog.HandlerOptions{Level: lvl}
	if env("WAYPOINT_LOG_FORMAT", "json") == "text" {
		return slog.New(slog.NewTextHandler(os.Stderr, opts))
	}
	return slog.New(slog.NewJSONHandler(os.Stderr, opts))
}

// open opens the database and the service; logs, if set, keeps the log
// records for `wp server log` (serve only).
func open(ctx context.Context, log *slog.Logger, logs *core.LogRing) (*core.Service, *db.DB, error) {
	path := env("WAYPOINT_DB", "data/waypoint.db")
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, nil, err
	}
	d, err := db.Open(ctx, path)
	if err != nil {
		return nil, nil, err
	}
	keep, err := strconv.Atoi(env("WAYPOINT_BACKUP_KEEP", "14"))
	if err != nil || keep < 1 {
		log.Warn("WAYPOINT_BACKUP_KEEP must be a positive number; keeping 14", "value", os.Getenv("WAYPOINT_BACKUP_KEEP"))
		keep = 14
	}
	go core.WarmLogin()
	svc := core.New(d, core.Config{
		BaseURL:    env("WAYPOINT_BASE_URL", "http://localhost:8080"),
		BackupDir:  backupDir(path),
		BackupKeep: keep,

		PreDeployBackupKeep: preDeployBackupKeep(log),

		TranscriptDir:   transcriptDir(path),
		TranscriptMaxMB: transcriptMaxMB(log),
		Egress:          core.EgressPolicy{BlockPrivate: envBool("WAYPOINT_EGRESS_BLOCK_PRIVATE")},
		CheckReportURLs: checkReportURLs(log),

		MaxAttachmentMB: maxAttachmentMB(log),
		Logs:            logs,
		Version:         version,
		Assistant: core.AssistantDefaults{
			KeyHeader: env("WAYPOINT_ASSISTANT_KEY_HEADER", ""),
			AgentURL:  env("WAYPOINT_ASSISTANT_AGENT_URL", ""),
		},
		MeaningURL:   env("WAYPOINT_AI_MEANING_URL", ""),
		MeaningToken: os.Getenv("WAYPOINT_AI_MEANING_TOKEN"),
		DecideURL:    env("WAYPOINT_DECIDE_URL", ""),
		DecideToken:  os.Getenv("WAYPOINT_DECIDE_TOKEN"),
	}, log)
	for _, legacy := range []string{"WAYPOINT_FABLE_ESCALATE_UNTIL", "WAYPOINT_NEON_ESCALATE_UNTIL"} {
		if strings.TrimSpace(os.Getenv(legacy)) != "" {
			log.Warn(legacy + " is no longer used and is ignored; configure complex job escalation at runtime in Admin -> AI or with wp runner escalation")
		}
	}
	return svc, d, nil
}

// preDeployBackupKeep reads WAYPOINT_DEPLOY_BACKUP_KEEP, which
// deploy/remote-deploy.sh prunes pre-deploy copies by too.
func preDeployBackupKeep(log *slog.Logger) int {
	v := env("WAYPOINT_DEPLOY_BACKUP_KEEP", strconv.Itoa(db.DefaultPreDeployBackupKeep))
	keep, err := strconv.Atoi(v)
	if err != nil || keep < 1 {
		log.Warn("WAYPOINT_DEPLOY_BACKUP_KEEP must be a positive number; keeping the default",
			"value", v, "keep", db.DefaultPreDeployBackupKeep)
		return db.DefaultPreDeployBackupKeep
	}
	return keep
}

// checkReportURLs reads WAYPOINT_CHECK_REPORT_URLS, a comma-separated list of
// trusted check-status report URL prefixes (for example,
// http://10.2.0.246:15380/reports/). Invalid values log a warning and leave
// external check report fetching disabled.
func checkReportURLs(log *slog.Logger) []string {
	raw := strings.TrimSpace(os.Getenv("WAYPOINT_CHECK_REPORT_URLS"))
	if raw == "" {
		return nil
	}
	urls, err := core.ParseCheckReportURLs(raw)
	if err != nil {
		// Do not log the raw value: rejected values may hold embedded credentials.
		log.Warn("WAYPOINT_CHECK_REPORT_URLS is invalid; external check report fetching disabled", "err", err)
		return nil
	}
	return urls
}

// chatURL reads WAYPOINT_CHAT_URL, the origin of a self-hosted wp-chat instance
// embedded at /chat. Invalid values log a warning and leave chat disabled.
func chatURL(log *slog.Logger) string {
	raw := strings.TrimSpace(os.Getenv("WAYPOINT_CHAT_URL"))
	if raw == "" {
		return ""
	}
	u, err := api.ParseChatURL(raw)
	if err != nil {
		// Do not log the raw value: rejected values may hold embedded credentials or pairing tokens.
		log.Warn("WAYPOINT_CHAT_URL is invalid; embedded chat disabled", "err", err)
		return ""
	}
	return u
}

// maxAttachmentMB reads WAYPOINT_MAX_ATTACHMENT_MB, the size limit of one
// attached file (25 unless set).
func maxAttachmentMB(log *slog.Logger) int {
	v := env("WAYPOINT_MAX_ATTACHMENT_MB", "")
	if v == "" {
		return core.DefaultMaxAttachmentMB
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > 1024 {
		log.Warn("WAYPOINT_MAX_ATTACHMENT_MB must be a number from 1 to 1024; using the default", "value", v, "default", core.DefaultMaxAttachmentMB)
		return core.DefaultMaxAttachmentMB
	}
	return n
}

// cliDir holds the wp binaries served at /cli: WAYPOINT_CLI_DIR, or a cli
// folder next to this executable (where `make build` puts them).
func cliDir() string {
	if v := env("WAYPOINT_CLI_DIR", ""); v != "" {
		return v
	}
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return filepath.Join(filepath.Dir(exe), "cli")
}

// backupDir is where daily backups go: WAYPOINT_BACKUP_DIR, or a backups
// folder next to the database. "off" disables them.
func backupDir(dbPath string) string {
	switch v := env("WAYPOINT_BACKUP_DIR", ""); v {
	case "off", "none":
		return ""
	case "":
		return filepath.Join(filepath.Dir(dbPath), "backups")
	default:
		return v
	}
}

// logDir is where the server log's day files go: WAYPOINT_LOG_DIR, or a
// logs folder next to the database. "off" keeps the log in memory only.
func logDir(dbPath string) string {
	switch v := env("WAYPOINT_LOG_DIR", ""); v {
	case "off", "none":
		return ""
	case "":
		return filepath.Join(filepath.Dir(dbPath), "logs")
	default:
		return v
	}
}

func run(args []string) error {
	cmd := "serve"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	log := newLogger()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	switch cmd {
	case "version":
		fmt.Println(version)
		return nil
	case "healthcheck":
		return healthcheck(ctx)
	case "serve":
		return serve(ctx, log)
	case "invite":
		fs := flag.NewFlagSet("invite", flag.ExitOnError)
		admin := fs.Bool("admin", false, "make the new user an admin")
		var rest []string
		for _, a := range args {
			if a == "--admin" || a == "-admin" {
				*admin = true
			} else {
				rest = append(rest, a)
			}
		}
		if err := fs.Parse(rest); err != nil {
			return err
		}
		svc, d, err := open(ctx, log, nil)
		if err != nil {
			return err
		}
		defer func() { _ = d.Close() }()
		link, err := svc.CreateInvite(ctx, core.SystemActor(), fs.Arg(0), *admin, 7*24*time.Hour)
		if err != nil {
			return err
		}
		fmt.Println(link.URL)
		return nil
	case "backup":
		return runBackup(ctx, args)
	case "reset-password":
		if len(args) != 1 {
			return errors.New("usage: waypoint reset-password <username>")
		}
		svc, d, err := open(ctx, log, nil)
		if err != nil {
			return err
		}
		defer func() { _ = d.Close() }()
		users, err := svc.ListUsers(ctx, core.SystemActor())
		if err != nil {
			return err
		}
		for _, u := range users {
			if strings.EqualFold(u.Username, args[0]) || strings.EqualFold(u.Email, args[0]) {
				link, err := svc.CreateResetLink(ctx, core.SystemActor(), u.ID)
				if err != nil {
					return err
				}
				fmt.Println(link.URL)
				return nil
			}
		}
		return fmt.Errorf("no user %q", args[0])
	}
	return fmt.Errorf("unknown command %q (serve, invite, reset-password, backup, healthcheck, version)", cmd)
}

// maxHeadroomMB (1 PiB) keeps --headroom-mb in bytes, added to the database's
// size, well inside an int64.
const maxHeadroomMB = 1 << 30

func runBackup(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("backup", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	checkSpace := fs.Bool("check-space", false, "verify free disk space before writing, pruning old matching backups first if needed")
	prunePrefix := fs.String("prune-prefix", "", "filename prefix of *.db backups in the output directory to prune (required with --keep)")
	keep := fs.Int("keep", 0, "how many backups matching --prune-prefix to keep (including the new one)")
	headroomMB := fs.Int("headroom-mb", 0, "free-space headroom in MiB above the database size (0: automatic)")
	unique := fs.Bool("unique", false, "if <file> already exists, append a UTC timestamp instead of failing")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: waypoint backup [--check-space] [--prune-prefix PREFIX --keep N] [--headroom-mb N] [--unique] <file>")
	}
	if *headroomMB < 0 || *headroomMB > maxHeadroomMB {
		return fmt.Errorf("--headroom-mb must be between 0 and %d", maxHeadroomMB)
	}
	path := env("WAYPOINT_DB", "data/waypoint.db")
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil { // #nosec G703 -- WAYPOINT_DB is operator config
		return err
	}
	d, err := db.Open(ctx, path)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	res, err := d.ManagedBackup(ctx, db.ManagedBackupOptions{
		Path:          fs.Arg(0),
		UniqueSuffix:  *unique,
		PrunePrefix:   *prunePrefix,
		Keep:          *keep,
		CheckSpace:    *checkSpace,
		HeadroomBytes: int64(*headroomMB) << 20,
	})
	if err != nil {
		return err
	}
	fmt.Println("wrote", res.Path)
	if len(res.Pruned) > 0 {
		fmt.Printf("pruned %d old %s backup(s)\n", len(res.Pruned), *prunePrefix)
	}
	if res.PruneErr != nil {
		fmt.Fprintf(os.Stderr, "waypoint: warning: prune backup: %v\n", res.PruneErr)
	}
	return nil
}

// healthcheck probes the local server, for container health checks
// (distroless images have no curl).
func healthcheck(ctx context.Context) error {
	addr := env("WAYPOINT_ADDR", ":8080")
	if strings.HasPrefix(addr, ":") {
		addr = "127.0.0.1" + addr
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/healthz", nil)
	if err != nil {
		return err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("healthz: %s", res.Status)
	}
	return nil
}

func serve(ctx context.Context, log *slog.Logger) error {
	stopTracing, err := tracing.Setup(ctx, version, log)
	if err != nil {
		return fmt.Errorf("tracing: %w", err)
	}
	if tracing.Enabled() {
		log = slog.New(tracing.LogHandler(log.Handler()))
		log.Info("tracing on (OTLP over HTTP)")
	}
	logs := core.NewLogRing(core.DefaultLogRecords, core.DefaultLogAge)
	logs.AddEnvSecrets(os.Environ())
	if dir := logDir(env("WAYPOINT_DB", "data/waypoint.db")); dir != "" {
		days, err := strconv.Atoi(env("WAYPOINT_LOG_DAYS", strconv.Itoa(core.DefaultLogDays)))
		if err != nil || days < 1 {
			log.Warn("WAYPOINT_LOG_DAYS must be a positive number; keeping the default", "value", os.Getenv("WAYPOINT_LOG_DAYS"), "days", core.DefaultLogDays)
			days = core.DefaultLogDays
		}
		if err := logs.Persist(dir, days, core.DefaultLogDirBytes); err != nil {
			log.Warn("log files off: the log is kept in memory only", "dir", dir, "err", err)
		} else {
			defer logs.Close()
		}
	}
	log = slog.New(logs.Handler(log.Handler()))
	slog.SetDefault(log)
	// Registered after logs.Close's defer, so it runs before it: what the
	// shutdown logs is still kept.
	defer func() {
		flush, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := stopTracing(flush); err != nil {
			log.Warn("tracing shutdown", "err", err)
		}
	}()
	svc, d, err := open(ctx, log, logs)
	if err != nil {
		return err
	}
	log = svc.Log()
	slog.SetDefault(log)
	defer func() { _ = d.Close() }()
	svc.LoadLogSecrets(ctx)
	svc.StartHub()
	if err := svc.AssignPageCodes(ctx); err != nil {
		log.Warn("page codes not assigned", "err", err)
	}
	if err := svc.AssignDesignCodes(ctx); err != nil {
		log.Warn("decision codes not assigned", "err", err)
	}
	if link, err := svc.BootstrapInvite(ctx); err != nil {
		return err
	} else if link != nil {
		fmt.Fprintf(os.Stderr, "\n  Create your admin account: %s\n\n", link.URL)
		log.Warn("no users yet: open the admin link printed on stderr (valid 24h), or run `waypoint invite --admin`")
	}
	if u := env("WAYPOINT_AI_OPENCODE_URL", ""); u != "" {
		if err := svc.EnsureDefaultAI(ctx, u, os.Getenv("WAYPOINT_AI_OPENCODE_PASSWORD"), env("WAYPOINT_AI_MODEL", "opencode/big-pickle")); err != nil {
			log.Warn("default AI provider not set up", "err", err)
		}
	}
	if g, notices, err := gatewayFromEnv(os.Getenv); err != nil {
		log.Warn("LLM gateway not set up", "err", err)
	} else if g != nil {
		for _, n := range notices {
			log.Warn(n)
		}
		if err := svc.EnsureLLMGateway(ctx, *g); err != nil {
			log.Warn("LLM gateway not set up", "err", err)
		}
	}
	if err := svc.EnsureReviewModels(ctx); err != nil {
		log.Warn("review models not set up", "err", err)
	}
	trusted, err := api.ParseTrustedProxies(os.Getenv("WAYPOINT_TRUST_PROXY"))
	if err != nil {
		log.Error("WAYPOINT_TRUST_PROXY", "err", err)
		os.Exit(1)
	}
	srv := api.New(svc, api.Config{
		CLIDir:         cliDir(),
		BaseURL:        svc.BaseURL(),
		TrustedProxies: trusted,
		MetricsToken:   env("WAYPOINT_METRICS_TOKEN", ""),
		DevProxy:       env("WAYPOINT_DEV_PROXY", ""),
		ChatURL:        chatURL(log),
		Version:        version,
	}, log)
	httpSrv := &http.Server{
		Addr:              env("WAYPOINT_ADDR", ":8080"),
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       2 * time.Minute,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}
	httpSrv.RegisterOnShutdown(srv.Shutdown)
	// Run the 0416 mirror reconciliation synchronously and fail-closed before
	// anything serves: until it succeeds, pre-upgrade mirror issues, comments,
	// and PR text are still live in the database as the old trusted-mirror
	// code left them. Any forge re-reads it starts run in the background and
	// are tracked durably via pull_requests.reread_comments. No-op without the
	// migration's flag.
	if err := svc.ReconcileMirrorImports(ctx); err != nil {
		return fmt.Errorf("reconcile mirror imports: %w", err)
	}
	go svc.RunScheduler(ctx)
	go svc.RunBots(ctx)
	go svc.RunAutomationRuns(ctx)
	errc := make(chan error, 1)
	go func() {
		log.Info("listening", "addr", httpSrv.Addr, "base_url", svc.BaseURL(), "version", version)
		errc <- httpSrv.ListenAndServe()
	}()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = httpSrv.Shutdown(shutdown)
	svc.Close()
	svc.Wait()
	return err
}

// transcriptMaxMB reads WAYPOINT_TRANSCRIPT_MAX_MB, the most the transcript
// archive stores before it refuses uploads (0 or unset: no cap). Nothing is
// ever deleted to make room.
func transcriptMaxMB(log *slog.Logger) int {
	v := env("WAYPOINT_TRANSCRIPT_MAX_MB", "")
	if v == "" {
		return 0
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		log.Warn("WAYPOINT_TRANSCRIPT_MAX_MB must be a number of megabytes, 0 for no cap; using no cap", "value", v)
		return 0
	}
	return n
}

// transcriptDir is where the transcript archive's compressed pieces go:
// WAYPOINT_TRANSCRIPT_DIR, or a transcripts folder next to the database.
// "off" keeps no archive.
func transcriptDir(dbPath string) string {
	switch v := env("WAYPOINT_TRANSCRIPT_DIR", ""); v {
	case "off", "none":
		return ""
	case "":
		return filepath.Join(filepath.Dir(dbPath), "transcripts")
	default:
		return v
	}
}
