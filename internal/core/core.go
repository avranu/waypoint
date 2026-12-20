// Package core is Waypoint's domain: users, projects, issues, sprints, time
// tracking, automations, notifications and reports, stored in SQLite.
//
// Every operation takes the acting user (an Actor) and checks access itself,
// so the HTTP API, the MCP server and automations all go through the same
// rules. Mutations record Events in the same transaction; once the
// transaction commits the events are dispatched to automations,
// notifications, outbound webhooks and live-update subscribers.
package core

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/alignment"
	"git.jmann.me/claude/waypoint/internal/core/decide"
	"git.jmann.me/claude/waypoint/internal/core/email"
	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/core/meaning"
	"git.jmann.me/claude/waypoint/internal/core/pipeline"
	"git.jmann.me/claude/waypoint/internal/core/requestreview"
	"git.jmann.me/claude/waypoint/internal/core/stages"
	"git.jmann.me/claude/waypoint/internal/core/users"
	"git.jmann.me/claude/waypoint/internal/db"
)

// Config holds settings the domain needs from the environment.
type Config struct {
	// BaseURL is the externally visible URL, used in links sent elsewhere
	// (notifications, webhooks, calendar feeds, invite links).
	BaseURL string
	// BackupDir, if set, receives a daily copy of the database; the newest
	// BackupKeep copies are kept.
	BackupDir  string
	BackupKeep int
	// PreDeployBackupKeep is how many pre-deploy copies in BackupDir are kept
	// (WAYPOINT_DEPLOY_BACKUP_KEEP); 0 means db.DefaultPreDeployBackupKeep.
	PreDeployBackupKeep int
	// TranscriptDir holds the transcript archive's compressed pieces
	// (WAYPOINT_TRANSCRIPT_DIR, WP-1466); empty keeps no archive.
	TranscriptDir string
	// TranscriptMaxMB caps the archive's stored bytes (0: no cap); an upload
	// that would pass it is refused (ErrTranscriptQuota).
	TranscriptMaxMB int
	// MaxAttachmentMB bounds one attached file (WAYPOINT_MAX_ATTACHMENT_MB);
	// 0 means DefaultMaxAttachmentMB.
	MaxAttachmentMB int
	// Egress limits where webhooks, Gotify and automation calls may go.
	Egress EgressPolicy
	// Logs keeps the recent log records for `wp server log` (WP-375); nil
	// keeps none.
	Logs *LogRing
	// Version is the running build's, for `wp server status`.
	Version string
	// Assistant is the site's defaults for an assistant's gate, for the
	// assistants that leave their own empty (WP-459).
	Assistant AssistantDefaults
	// MeaningURL is the meaning service's (WAYPOINT_AI_MEANING_URL): the
	// embedding and NLI models the goal judgements score with (WP-1035).
	// Empty: they go without. MeaningToken, when set, is sent as a bearer
	// token.
	MeaningURL, MeaningToken string
	// DecideURL is an optional free/local System One or /v1/decisions endpoint
	// (WAYPOINT_DECIDE_URL) for Stage-1 behavioral alignment screening (WP-2277).
	// DecideToken, when set, is sent as a bearer token (WAYPOINT_DECIDE_TOKEN).
	DecideURL, DecideToken string
	// NeonEscalateUntil overrides the expiry of the temporary pre-reset Neon
	// escalation window for complex Claude runner jobs
	// (WAYPOINT_NEON_ESCALATE_UNTIL, WP-2500), which begins at tempNeonStart.
	// Empty is tempFableStart; "off", or a value that isn't an RFC 3339 time,
	// turns Neon escalation off independently of FableEscalateUntil.
	NeonEscalateUntil string
	// FableEscalateUntil overrides the expiry of the temporary Fable escalation
	// window for complex Claude runner jobs (WAYPOINT_FABLE_ESCALATE_UNTIL,
	// WP-2405), which begins at tempFableStart. Empty is tempFableDefaultUntil;
	// "off", or a value that isn't an RFC 3339 time, turns Fable escalation
	// off independently of NeonEscalateUntil.
	FableEscalateUntil string
}

// emailService is the email domain's operations; Service embeds it, so their
// methods are the facade's.
type emailService = email.Service

// usersService is the users domain's operations, embedded the same way.
type usersService = users.Service

// pipelineService is the quality pipeline domain's operations, embedded the same way.
type pipelineService = pipeline.Service

// alignmentService is the behavioral alignment domain's operations, embedded the same way.
type alignmentService = alignment.Service

// Service is the domain API.
type Service struct {
	*emailService
	*usersService
	*pipelineService
	*alignmentService

	db       *db.DB
	cfg      Config
	log      *slog.Logger
	http     *http.Client
	pushHTTP *http.Client
	Hub      *Hub

	// threadLocks orders forge resolve/unresolve calls on a pull request's
	// finding threads against the findings' state changes (lockThreads).
	threadLocks keyedMutex

	// snapshots shares periodic review health snapshot builds and holds their deadlines (WP-2608).
	snapshots snapshotRuns

	k              *kernel.Kernel
	mailer         *email.Mailer        // no access checks: automation sends through it
	users          *users.Store         // no access checks: sign-in, and what other domains need
	pipelines      *pipeline.Store      // no access checks: review rounds & efficacy sync
	stages         *stages.Store        // no access checks: structured multi-stage workflows (WP-2076)
	alignmentStore *alignment.Store     // no access checks: behavioral alignment engine & telemetry (WP-2277)
	reqReviews     *requestreview.Store // no access checks: async adversarial reviews on pending requests (WP-2499)
	reqReviewSlots chan struct{}
	reqReviewMu    sync.Mutex
	reqReviewing   map[int64]context.CancelFunc

	decideHTTP       *http.Client
	decideOnce       sync.Once
	decideLocal      decide.Decider
	decideErr        error
	alignmentSlots   chan struct{}
	alignmentDrillMu sync.Mutex

	afterTranscriptFile func()

	transcriptFilesChecked atomic.Bool

	removeAll func(string) error

	diskSpace func(dir string) (free, total int64, err error)

	// Optional server-level forge-sync /healthz URL (or WP_FORGE_SYNC_HEALTH_URL
	// env var) probed during admin/server-wide health snapshots. Never set from
	// per-project user input to prevent SSRF.
	forgeSyncHealthURL  string
	forgeSyncHTTPClient *http.Client

	started time.Time
	// neonUntil and fableUntil end the temporary escalation windows
	// (neonEscalationUntil, fableEscalationUntil).
	neonUntil  time.Time
	fableUntil time.Time
	jobs       *jobLedger

	feedbackBusy         atomic.Bool
	watchSweep           bgCoalescer
	babysitStaleSweep    bgCoalescer
	stageArbiterInFlight sync.Map

	// syncMiss is the repos whose forge sync last answered 404, by repo id:
	// the periodic sync waits longer after each one (repoMissBackoff). Kept in
	// memory: a restart tries them again and says so again.
	syncMissMu sync.Mutex
	syncMiss   map[int64]repoMiss

	// verifyRetryFails tracks pre-transaction failures of verifying follow-up
	// audit retries keyed by canonical pr-audit request key so repeated setup
	// errors honor verifyAuditRetryCooldown and verifyAuditMaxRetries.
	verifyRetryMu    sync.Mutex
	verifyRetryFails map[string]verifyRetryFail
	// verifySweepAfter is the last pull request id the verifying-retry sweep
	// checked; its next pass resumes after it (0: from the start).
	verifySweepAfter atomic.Int64
	// repostNewsAfterID is the last session id repostQueuedNews checked; its
	// next pass resumes after it (0: from the start).
	repostNewsAfterID atomic.Int64
	// expireRoundNewsAfterID is the last session_messages id the ended-round
	// sweep in expireOrphanNews checked (0: from the start; WP-2361).
	expireRoundNewsAfterID atomic.Int64
	// shipClaimMu serializes shipNewsNowFor's queued-message read against
	// enqueueSessionBatch's holder re-check + 'sending' claim so AwaitShipNews
	// and push delivery never double-deliver the same message (WP-2361).
	shipClaimMu sync.Mutex

	rnd             func() float64
	beta            func(a, b float64) float64
	trustSeeds      []string
	againTrustFault error
	healthReadFault func(projectID int64) error
	healthMu        sync.Mutex

	tracesLanded func(issueIDs []int64)

	beforeRoundWrite func(ctx context.Context)

	// transcriptReviewWindow is a test seam run once an audit's unlocked
	// transcript review returns: before its audit lock is taken again
	// (relocked false), and again once it is, before the review's outcome is
	// recorded (relocked true).
	transcriptReviewWindow func(auditID int64, relocked bool)

	failFanoutItems func() error

	// Per-Service test hooks for runner job enqueue/lookup so parallel tests
	// don't race on the package-level enqueueRunnerJob/lookupRunnerJob vars.
	enqueueJobFn func(ctx context.Context, s *Service, a *Actor, in RunnerJobInput) (*RunnerJob, error)
	lookupJobFn  func(ctx context.Context, s *Service, id int64) (*RunnerJob, error)

	baseUpdated             sync.Map
	gatewayRefused          sync.Map
	gatewayLimits           sync.Map
	gatewayLimitsRefreshing atomic.Bool
	gwHealth                gatewayHealth
	staleChecksRead         sync.Map

	footprintUnknown sync.Map

	baseMerged               sync.Map
	baseGen                  atomic.Uint64 // bumped by each merge Waypoint makes into a base: tips read before it are dropped
	baseRed                  sync.Map
	rerunRefusedAt           sync.Map
	transcriptReviewInFlight sync.Map
	auditSettlingTranscript  sync.Map // audit id -> unlocked transcript review is running for this audit
	cancelDraftMu            sync.Mutex
	cancelledDraftRuns       map[string]time.Time
	stackOpt                 sync.Map
	stackCommits             sync.Map
	renumberMu               sync.Mutex
	renumberingPR            map[int64]int
	supersededSweeping       atomic.Bool
	supersededCursor         atomic.Int64 // last pr_id the superseded sweep visited
	enrollCursor             atomic.Int64 // last pr_id enrollArmedBabysits visited
	supersessionChecking     sync.Map     // audit id -> a background safety-net check is under way (advanceAudit)
	poolSat                  sync.Map
	poolSatReading           atomic.Bool
	workLogReading           atomic.Bool
	prBodyWriting            atomic.Bool

	contains sync.Map

	bg sync.WaitGroup

	assistants assistantClients

	// forge API access, swappable in tests
	Forges ForgeClient
	// language models for AI tasks, swappable in tests
	LLM LLM
	// Meaning is the meaning service (package meaning); nil without one.
	Meaning       meaning.Models
	aiSlots       chan struct{}
	surplusSlot   chan struct{}
	aiMu          sync.Mutex
	cool          coolings
	aib           aiBudget
	auditSpent    auditSpentTracker
	aiQueued      map[int64]bool
	relating      int
	titling       int
	storying      map[int64]bool
	prepping      int
	prepAhead     map[int64]prepAheadMark
	trialing      bool
	prepPolMu     sync.Mutex
	prepPol       *prepPolicy
	prepPolStale  bool
	delegPolMu    sync.Mutex
	delegPolComp  sync.Mutex
	delegPol      *delegPolicy
	delegPolBusy  bool
	delegPolRetry time.Time
	delegPolErr   error
	goalPol       goalCtxCache
	screening     map[int64]bool
	rescreen      map[int64]bool
	rescreenAll   map[int64]bool
	reqScreening  map[int64]bool
	reqRescreen   map[int64]bool
	drilling      bool
	driftChecks   map[int64]bool

	botKick              chan struct{}
	botMu                sync.Mutex
	botCancels           map[int64]context.CancelFunc
	ownDraftsMu          sync.Mutex
	ownDrafts            map[string]int
	codeRabbitMu         sync.Mutex
	codeRabbitInFlight   map[int64]int
	codeRabbitPRInFlight map[int64]bool
	tidyCache            sync.Map
	goneRepos            sync.Map
	defaultBranches      sync.Map
	botLogins            sync.Map
	foreignStatuses      sync.Map
	foreignAnswers       sync.Map

	runners   runnerState
	prWait    prWaiters
	autoRuns  autoRuns
	countMu   sync.Mutex
	dashFixMu sync.Mutex

	terms   termsCache
	similar similarCache
	graph   graphCache
	meaning conceptState
	ranker  rankerState
	goals   goalState

	sessCache        sessionCache
	stopWaits        stopWaits
	shipWaits        shipWaits
	babysitLocks     keyedLocks
	heldBeforeHook   func(ctx context.Context, pr *PullRequest, ref string, files []string) ([]heldFile, error) // tests: stands in for heldBefore's forge reads
	babysitSweep     sweepMark                                                                                  // the babysit sweep that is running, if one is (CheckBabysits)
	coverLooked      sync.Map
	heldLooked       sync.Map // by pull request id, its last heldLook (raiseWhileHeld, dispatchRound)
	shipLocks        keyedLocks
	branchLocks      namedLocks
	objectiveLocks   keyedLocks
	objectiveWatched atomic.Int64
	heldChecks       sync.Map
	auditLocks       keyedLocks
	ciBoard          ciBoardCache
	runnerFaults     runnerFaultLog
	ciLimits         workflowLimitCache
	envs             *envRunner

	// Webhook-driven re-reads of a pull request, coalesced (pr_sync.go).
	prSyncMu    sync.Mutex
	prSyncs     map[int64]*prSyncState
	prNews      map[int64]uint64 // review news no sync has recorded yet
	prApplied   map[int64]uint64 // the read of the reviews recorded last
	prSeq       atomic.Uint64    // numbers reads of the reviews and their news
	prSyncDelay time.Duration
	prSyncAfter func(time.Duration) <-chan time.Time // tests; time.After if nil

	bgCtx    context.Context
	bgCancel context.CancelFunc
}

// New returns a Service backed by d.
func New(d *db.DB, cfg Config, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	s := &Service{
		db:          d,
		cfg:         cfg,
		http:        cfg.Egress.client(15 * time.Second),
		Hub:         NewHub(),
		prSyncDelay: prSyncDelay,
	}
	s.jobs = newJobLedger(cfg.Logs, func() time.Time { return s.now() })
	s.log = slog.New(&sourceHandler{ledger: s.jobs, next: log.Handler()})
	s.k = kernel.New(d, s.log)
	s.mailer = email.NewMailer(s.k)
	s.emailService = email.New(s.mailer)
	s.users = users.NewStore(s.k, users.Options{BaseURL: s.BaseURL, ArchivesTranscripts: func() bool { return s.cfg.TranscriptDir != "" }}, users.Hooks{
		CredentialsChanged: func(ctx context.Context, t *kernel.Tx, userID int64) error {
			return dropPushSubscriptions(ctx, t, userID)
		},
		JobScope:     s.jobScope,
		BeforeDelete: s.handOverProjects,
	})
	s.usersService = users.New(s.users)
	s.stages = stages.NewStore(s.k)
	s.pipelines, s.pipelineService = pipeline.New(s.k, pipeline.RoleChecker{
		ProjectIDByKey: func(ctx context.Context, key string) (int64, error) {
			p, err := s.projectByKey(ctx, key)
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return 0, ErrNotFound
				}
				return 0, err
			}
			return p.ID, nil
		},
		RequireRead: func(ctx context.Context, actor *kernel.Actor, projectID int64) error {
			return s.requireProjectRole(ctx, s.db.R, actor, projectID, RoleViewer)
		},
		RequireOwner: func(ctx context.Context, actor *kernel.Actor, projectID int64) error {
			return s.requireProjectRole(ctx, s.db.R, actor, projectID, RoleOwner)
		},
		RequireEdit: func(ctx context.Context, actor *kernel.Actor, projectID int64) error {
			return s.requireProjectRole(ctx, s.db.R, actor, projectID, RoleEditor)
		},
		ResolveIssueInProject: func(ctx context.Context, actor *kernel.Actor, projectID int64, issueKey string) (int64, error) {
			iss, _, err := s.getIssueFor(ctx, s.db.R, actor, issueKey, RoleViewer, false)
			if err != nil {
				return 0, err
			}
			if iss.ProjectID != projectID {
				return 0, kernel.ErrNotFound
			}
			return iss.ID, nil
		},
	})
	s.k.Persist(persistedKinds...)
	s.k.OnEmit(noteSession)
	s.k.OnEmit(stampEvent)
	s.k.AfterCommit = s.dispatch
	s.subscribe()
	s.started = s.now()
	s.neonUntil = s.neonEscalationUntil(cfg.NeonEscalateUntil)
	s.fableUntil = s.fableEscalationUntil(cfg.FableEscalateUntil)
	if now := s.now(); now.Before(s.neonUntil) && tempNeonStart.Before(s.neonUntil) {
		log.Info("temporary pre-reset Neon escalation of complex Claude runner jobs", "from", tempNeonStart, "until", s.neonUntil, "model", assessorModel)
	}
	if now := s.now(); now.Before(s.fableUntil) && tempFableStart.Before(s.fableUntil) {
		log.Info("temporary Fable escalation of complex Claude runner jobs", "from", tempFableStart, "until", s.fableUntil)
	}
	forgeEgress := cfg.Egress
	forgeEgress.AllowLoopback = true
	d.SetSlowHandler(func(ss db.SlowStatement) { s.log.Info(ss.String()) })
	d.SetCheckpointHandler(func(ev db.CheckpointIssue) {
		if ev.Err != nil {
			s.log.Warn("sqlite: WAL checkpoint failed", "err", ev.Err)
			return
		}
		s.log.Warn("sqlite: WAL checkpoint blocked by active reader", "busy", ev.Busy, "log_pages", ev.LogPages, "checkpointed", ev.Checkpointed)
	})
	s.Forges = &httpForgeClient{http: forgeEgress.client(forgeTimeout), patient: forgeEgress.client(forgePatientTimeout)}
	s.LLM = &httpLLM{http: forgeEgress.streamClient(llmHeaderTimeout)}
	s.initAlignment(forgeEgress)
	s.reqReviews = requestreview.NewStore(s.k)
	s.reqReviewSlots = make(chan struct{}, 2)
	s.reqReviewing = map[int64]context.CancelFunc{}
	if strings.TrimSpace(cfg.MeaningURL) != "" {
		s.Meaning = meaning.NewHTTP(cfg.MeaningURL, cfg.MeaningToken, forgeEgress.client(meaning.Timeout), s.log, func() time.Time { return s.now() })
	}
	s.envs = newEnvRunner(cfg.Egress)
	s.botKick = make(chan struct{}, 1)
	s.botCancels = map[int64]context.CancelFunc{}
	s.aiSlots = make(chan struct{}, 2)
	s.surplusSlot = make(chan struct{}, 1)
	s.aiQueued = map[int64]bool{}
	s.storying = map[int64]bool{}
	s.screening = map[int64]bool{}
	s.rescreen = map[int64]bool{}
	s.rescreenAll = map[int64]bool{}
	s.reqScreening = map[int64]bool{}
	s.reqRescreen = map[int64]bool{}
	s.driftChecks = map[int64]bool{}
	s.bgCtx, s.bgCancel = context.WithCancel(context.Background())
	s.Hub.observe = s.onGoalEvent
	pushEgress := cfg.Egress
	pushEgress.BlockPrivate = true
	s.pushHTTP = pushEgress.client(15 * time.Second)
	return s
}

// SetClock replaces the clock; for tests.
func (s *Service) SetClock(f func() time.Time) { s.k.SetClock(f) }

// Close stops queued background work (AI estimates); in-flight deliveries
// still finish, so call Wait after it.
func (s *Service) Close() {
	s.jobs.stop()
	s.bgCancel()
}

// Wait blocks until background deliveries finish.
func (s *Service) Wait() { s.bg.Wait() }

// Ping checks the database can answer, for health checks.
func (s *Service) Ping(ctx context.Context) error {
	var one int
	return s.db.R.QueryRowContext(ctx, `SELECT 1`).Scan(&one)
}

// BaseURL is the configured external URL without a trailing slash.
func (s *Service) BaseURL() string { return strings.TrimRight(s.cfg.BaseURL, "/") }

// now is the time by the service's clock (the kernel's).
func (s *Service) now() time.Time { return s.k.Now() }

func (s *Service) nowMS() int64 { return s.k.NowMS() }

func (s *Service) goBG(f func()) {
	s.bg.Add(1)
	go func() {
		defer s.bg.Done()
		f()
	}()
}

// draftsHidden is a SQL condition that leaves out drafts in table alias
// t when the actor mustn't see them ("1" otherwise).
func draftsHidden(actor *Actor, t string) string {
	if actor.HidesDrafts() {
		return t + ".draft = 0"
	}
	return "1"
}

// tx wraps a write transaction and collects events to dispatch on commit; the
// transaction itself is the kernel's.
type tx struct {
	*kernel.Tx
	s *Service
}

type queryer = kernel.Queryer

// write runs f in a write transaction, then any afterUpdate work still queued,
// commits, and dispatches the events. When f fails, the queued work is dropped.
func (s *Service) write(ctx context.Context, actor *Actor, f func(t *tx) error) error {
	return s.k.WriteSkip(ctx, actor, 1, func(kt *kernel.Tx) error { return f(&tx{Tx: kt, s: s}) })
}

// queryIDs runs a query returning one integer column.
func queryIDs(ctx context.Context, q queryer, query string, args ...any) ([]int64, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// nullUser is a user id column value; the system actor (id 0) is NULL.
func nullUser(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}

func nullStr(v *string) any {
	if v == nil || *v == "" {
		return nil
	}
	return *v
}

func nullFloat(v *float64) any {
	if v == nil {
		return nil
	}
	return *v
}

func ptrInt(n sql.NullInt64) *int64 {
	if !n.Valid {
		return nil
	}
	v := n.Int64
	return &v
}

func ptrStr(n sql.NullString) *string {
	if !n.Valid {
		return nil
	}
	v := n.String
	return &v
}

func ptrFloat(n sql.NullFloat64) *float64 {
	if !n.Valid {
		return nil
	}
	v := n.Float64
	return &v
}

// Opt is a JSON field that distinguishes "absent" from "null": Set is true
// when the field was present, and Value is nil when it was null.
type Opt[T any] struct {
	Set   bool
	Value *T
}

func (o *Opt[T]) UnmarshalJSON(b []byte) error {
	o.Set = true
	if string(b) == "null" {
		o.Value = nil
		return nil
	}
	var v T
	if err := jsonUnmarshal(b, &v); err != nil {
		return err
	}
	o.Value = &v
	return nil
}

// Some returns a set Opt holding v.
func Some[T any](v T) Opt[T] { return Opt[T]{Set: true, Value: &v} }

// Null returns a set Opt holding null.
func Null[T any]() Opt[T] { return Opt[T]{Set: true} }

// Log returns the service's logger.
func (s *Service) Log() *slog.Logger { return s.log }
