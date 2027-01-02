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
	"git.jmann.me/claude/waypoint/internal/core/bugreports"
	"git.jmann.me/claude/waypoint/internal/core/decide"
	"git.jmann.me/claude/waypoint/internal/core/email"
	"git.jmann.me/claude/waypoint/internal/core/escape"
	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/core/meaning"
	"git.jmann.me/claude/waypoint/internal/core/pipeline"
	"git.jmann.me/claude/waypoint/internal/core/project"
	"git.jmann.me/claude/waypoint/internal/core/requestreview"
	"git.jmann.me/claude/waypoint/internal/core/slot"
	"git.jmann.me/claude/waypoint/internal/core/stages"
	"git.jmann.me/claude/waypoint/internal/core/strength"
	"git.jmann.me/claude/waypoint/internal/core/users"
	"git.jmann.me/claude/waypoint/internal/core/views"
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
}

// pendingEventWakeup tracks an in-memory retry for an event-driven wakeup
// (safety release, stage abort, stage handoff, request decision) that hit a
// transient DB fault before queueing a session_messages row (WP-2737, Audit 5923.2).
type pendingEventWakeup struct {
	key       string
	createdAt int64
	tries     int
	run       func(ctx context.Context) bool
}

// emailService is the email domain's operations; Service embeds it, so their
// methods are the facade's.
type emailService = email.Service

// usersService is the users domain's operations, embedded the same way.
type usersService = users.Service

// projectService is the project domain's operations, embedded the same way.
type projectService = project.Service

// pipelineService is the quality pipeline domain's operations, embedded the same way.
type pipelineService = pipeline.Service

// alignmentService is the behavioral alignment domain's operations, embedded the same way.
type alignmentService = alignment.Service

// viewsService is the saved-views domain's operations, embedded the same way.
type viewsService = views.Service

// escapeService is the escape-ledger domain's operations, embedded the same way.
type escapeService = escape.Service

// slotService is the slot-holds domain's operations, embedded the same way.
type slotService = slot.Service

// bugreportsService is the bug-reports domain's operations, embedded the same way.
type bugreportsService = bugreports.Service

// Service is the domain API.
type Service struct {
	*emailService
	*usersService
	*projectService
	*pipelineService
	*alignmentService
	*viewsService
	*escapeService
	*slotService
	*bugreportsService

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

	// modelLists caches each AI provider's /models response per Service instance.
	modelLists modelListsCache

	k              *kernel.Kernel
	mailer         *email.Mailer        // no access checks: automation sends through it
	users          *users.Store         // no access checks: sign-in, and what other domains need
	projects       *project.Store       // no access checks: project lookups and role checks
	pipelines      *pipeline.Store      // no access checks: review rounds & efficacy sync
	bugReports     *bugreports.Store    // no access checks: safety screening, clustering & sweeps (WP-ADR172)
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
	jobs    *jobLedger

	feedbackBusy         atomic.Bool
	safetyXCheckBusy     atomic.Bool
	safetyDrillProbeBusy atomic.Bool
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
	// pendingWakeups queues event-driven wakeups (safety release, stage abort,
	// stage handoff, request decision) that hit a transient DB error so
	// repostQueuedNews retries them once the DB recovers (WP-2737, Audit 5923.2).
	pendingWakeupsMu sync.Mutex
	pendingWakeups   []pendingEventWakeup
	// orphanDecisionAfterID is the last request id retryOrphanedDecisions
	// checked.
	orphanDecisionAfterID atomic.Int64
	// threadWakeupAfterID, worktreeWakeupAfterID, and worktreeWatchAfterID are
	// the last ids checked by rehomeThreadWakeups, rehomeWorktreeWakeups, and
	// rehomeWorktreeMergeWatches so mismatched-task rows on ended sessions
	// cannot starve later rows (Audit 6044.1, Audit 6062.3).
	threadWakeupAfterID   atomic.Int64
	worktreeWakeupAfterID atomic.Int64
	worktreeWatchAfterID  atomic.Int64
	// prMergeReconcileAfterID advances CheckArmedHeads past PRs whose forge
	// refresh fails so broken/flaky PRs cannot starve later merge-subscribed
	// PRs (WP-2737, c12233).
	prMergeReconcileAfterID atomic.Int64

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

	// auditLandingCache caches recent finished audit durations per CLI for
	// auditLandingChance (WP-2888), invalidated on finished audit jobs.
	auditLandingMu      sync.Mutex
	auditLandingCache   map[string]auditLandingSample
	auditLandingGen     uint64
	onAuditLandingQuery func() // test seam run after DB read and before cache store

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

	contains             sync.Map
	verifiedCarries      sync.Map     // "prID:headSHA:fromSHA:storedHash" -> positively verified legitimate carry (invalidateFalseCarry)
	verifiedCarriesCount atomic.Int64 // bounded cap for verifiedCarries

	bg bgGroup

	assistants assistantClients

	// forge API access, swappable in tests
	Forges ForgeClient
	// language models for AI tasks, swappable in tests
	LLM LLM
	// AllowUnconfiguredSafetyClear is a test-only opt-out that lets unreviewed
	// agent text and relayed bot text fall back to rule-only screening when no
	// safety screen model is configured. Production always leaves this false
	// (fail closed, WP-2710).
	AllowUnconfiguredSafetyClear bool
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
	botScreens           botScreenCache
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

	sessCache                       sessionCache
	stopWaits                       stopWaits
	shipWaits                       shipWaits
	babysitLocks                    keyedLocks
	overlapLocks                    keyedLocks
	overlapPRDispatchLocks          keyedLocks
	overlapClean                    overlapCleanCache
	overlapBeforeDispatchCommitHook func(overlapID, jobID int64)                                                               // tests: runs after EnqueueRunnerJob and before the dispatch CAS UPDATE
	heldBeforeHook                  func(ctx context.Context, pr *PullRequest, ref string, files []string) ([]heldFile, error) // tests: stands in for heldBefore's forge reads
	babysitSweep                    sweepMark                                                                                  // the babysit sweep that is running, if one is (CheckBabysits)
	coverLooked                     sync.Map
	heldLooked                      sync.Map // by pull request id, its last heldLook (raiseWhileHeld, dispatchRound)
	shipLocks                       keyedLocks
	branchLocks                     namedLocks
	issueOpenLocks                  namedLocks
	objectiveLocks                  keyedLocks
	objectiveWatched                atomic.Int64
	heldChecks                      sync.Map
	auditLocks                      keyedLocks
	ciBoard                         ciBoardCache
	runnerFaults                    runnerFaultLog
	ciLimits                        workflowLimitCache
	envs                            *envRunner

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
		http:        cfg.Egress.Client(15 * time.Second),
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
	s.projects = project.NewStore(s.k, s.users, project.Hooks{
		CreateDefaultAutomations: func(ctx context.Context, t *kernel.Tx, projectID int64) error {
			return s.createDefaultAutomations(ctx, &tx{Tx: t, s: s}, projectID)
		},
		GuestOpenCount: func(ctx context.Context, actor *kernel.Actor, key string) (int, error) {
			res, err := s.Search(ctx, actor, SearchParams{Query: "is:open", Project: key, Limit: 1})
			if err != nil {
				return 0, err
			}
			return res.Total, nil
		},
		ListSprints: s.listSprints,
		MoveStatusIssues: func(ctx context.Context, t *kernel.Tx, actor *kernel.Actor, statusID int64, targetName string) error {
			ids, err := kernel.QueryIDs(ctx, t, `SELECT id FROM issues WHERE status_id = ?`, statusID)
			if err != nil {
				return err
			}
			wt := &tx{Tx: t, s: s}
			for _, id := range ids {
				i, err := s.issueByID(ctx, wt, id, false)
				if err != nil {
					return err
				}
				if err := s.applyPatch(ctx, wt, actor, i, IssuePatch{Status: &targetName}); err != nil {
					return err
				}
			}
			return nil
		},
		BeforeDeleteProject: func(ctx context.Context, t *kernel.Tx, projectID int64) error {
			rows, err := t.QueryContext(ctx, `SELECT forge_id, repo, hook_id FROM project_repos WHERE project_id = ? AND hook_id != ''`, projectID)
			if err != nil {
				return err
			}
			var hooks []*repoHookJob
			for rows.Next() {
				var forgeID int64
				j := &repoHookJob{}
				if err := rows.Scan(&forgeID, &j.repo, &j.hookID); err != nil {
					_ = rows.Close()
					return err
				}
				if f, err := s.forgeByID(ctx, forgeID); err == nil {
					j.remove = f
					hooks = append(hooks, j)
				}
			}
			rerr := rows.Err()
			_ = rows.Close()
			if rerr != nil {
				return rerr
			}
			for _, j := range hooks {
				t.Emit(withHint(&Event{Kind: EvRepoHook}, j))
			}
			return nil
		},
		PublishEvent: s.Hub.Publish,
	})
	s.projectService = project.New(s.projects)
	s.viewsService = views.New(s.k, s.projects)
	s.escapeService = escape.New(s.k, s.projects, s.projectService, escape.Hooks{
		MachinePlaces: s.escapeMachinePlaces,
	})
	s.slotService = slot.New(s.k)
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
	s.bugReports, s.bugreportsService = bugreports.New(s.k, bugreports.RoleChecker{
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
		ProjectKeyByID: func(ctx context.Context, projectID int64) (string, error) {
			var key string
			err := s.db.R.QueryRowContext(ctx, `SELECT key FROM projects WHERE id = ?`, projectID).Scan(&key)
			if errors.Is(err, sql.ErrNoRows) {
				return "", ErrNotFound
			}
			return key, err
		},
		RequireRead: func(ctx context.Context, actor *kernel.Actor, projectID int64) error {
			return s.requireProjectRole(ctx, s.db.R, actor, projectID, RoleViewer)
		},
		RequireEdit: func(ctx context.Context, actor *kernel.Actor, projectID int64) error {
			return s.requireProjectRole(ctx, s.db.R, actor, projectID, RoleEditor)
		},
		RequireOwner: func(ctx context.Context, actor *kernel.Actor, projectID int64) error {
			return s.requireProjectRole(ctx, s.db.R, actor, projectID, RoleOwner)
		},
		VerifyIssueInProject: func(ctx context.Context, projectID, issueID int64) error {
			var pid int64
			err := s.db.R.QueryRowContext(ctx, `SELECT project_id FROM issues WHERE id = ?`, issueID).Scan(&pid)
			if errors.Is(err, sql.ErrNoRows) || (err == nil && pid != projectID) {
				return kernel.NotFound("resolution issue")
			}
			return err
		},
		VerifyPRInProject: func(ctx context.Context, projectID, prID int64) error {
			var ok int
			err := s.db.R.QueryRowContext(ctx,
				`SELECT 1 FROM pull_requests pr
				JOIN project_repos r ON r.forge_id = pr.forge_id AND lower(r.repo) = lower(pr.repo)
				WHERE pr.id = ? AND r.project_id = ?`, prID, projectID).Scan(&ok)
			if errors.Is(err, sql.ErrNoRows) {
				return kernel.NotFound("pull request")
			}
			return err
		},
		VerifyRequestInProject: func(ctx context.Context, projectID, requestID int64) error {
			var pid sql.NullInt64
			err := s.db.R.QueryRowContext(ctx, `SELECT project_id FROM requests WHERE id = ?`, requestID).Scan(&pid)
			if errors.Is(err, sql.ErrNoRows) || (err == nil && (!pid.Valid || pid.Int64 != projectID)) {
				return kernel.NotFound("request")
			}
			return err
		},
		// The model an agent reports, sights and rejects as is the one the
		// server recorded for its runner job or session, as for rejecting an
		// audit finding (rejecterModel): not what it says of itself.
		ActorModel: func(ctx context.Context, q kernel.Queryer, actor *kernel.Actor) (strength.Model, error) {
			return rejecterModel(ctx, q, actor)
		},
		SessionStamp: func(ctx context.Context, q kernel.Queryer, actor *kernel.Actor) (session, task any) {
			return sessionStamp(ctx, q, actor)
		},
	})
	s.k.Persist(persistedKinds...)
	s.k.OnEmit(noteSession)
	s.k.OnEmit(stampEvent)
	s.k.AfterCommit = s.dispatch
	s.subscribe()
	s.started = s.now()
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
	s.Forges = &httpForgeClient{http: forgeEgress.Client(forgeTimeout), patient: forgeEgress.Client(forgePatientTimeout)}
	s.LLM = &httpLLM{http: forgeEgress.StreamClient(llmHeaderTimeout)}
	s.initAlignment(forgeEgress)
	s.reqReviews = requestreview.NewStore(s.k)
	s.reqReviewSlots = make(chan struct{}, 2)
	s.reqReviewing = map[int64]context.CancelFunc{}
	if strings.TrimSpace(cfg.MeaningURL) != "" {
		s.Meaning = meaning.NewHTTP(cfg.MeaningURL, cfg.MeaningToken, forgeEgress.Client(meaning.Timeout), s.log, func() time.Time { return s.now() })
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
	s.pushHTTP = pushEgress.Client(15 * time.Second)
	return s
}

// SetClock replaces the clock; for tests.
func (s *Service) SetClock(f func() time.Time) { s.k.SetClock(f) }

// Close stops queued background work (AI estimates) and pending ship-wait
// timers; in-flight deliveries still finish, so call Wait after it.
func (s *Service) Close() {
	s.jobs.stop()
	s.bgCancel()
	s.shipWaits.close()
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

// bgGroup tracks background goroutines for Service. Unlike sync.WaitGroup,
// Add(1) from zero is safe concurrently with Wait so timer callbacks and
// concurrent request handlers can start background work while Wait runs
// without triggering a WaitGroup Add/Wait data race (WP-2639).
type bgGroup struct {
	mu     sync.Mutex
	n      int
	ch     chan struct{} // non-nil while n > 0; closed when n returns to 0
	onWait func()        // test seam: called just before blocking in Wait
}

func (g *bgGroup) Add(delta int) {
	g.mu.Lock()
	if g.n == 0 && delta > 0 {
		g.ch = make(chan struct{})
	}
	g.n += delta
	if g.n < 0 {
		g.mu.Unlock()
		panic("core: negative bgGroup counter")
	}
	if g.n == 0 && g.ch != nil {
		close(g.ch)
		g.ch = nil
	}
	g.mu.Unlock()
}

func (g *bgGroup) Done() { g.Add(-1) }

func (g *bgGroup) Wait() {
	for {
		g.mu.Lock()
		ch, onWait := g.ch, g.onWait
		g.mu.Unlock()
		if ch == nil {
			return
		}
		if onWait != nil {
			onWait()
		}
		<-ch
	}
}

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

// Log returns the service's logger.
func (s *Service) Log() *slog.Logger { return s.log }

const escapeMachinePlacesSQL = `SELECT s.pid, s.repo, s.cwd
	FROM (
		SELECT project_id AS pid, repo, cwd, last_seen_at
		FROM agent_sessions
		WHERE user_id = ? AND worktree = 0 AND cwd != '' AND machine = ? COLLATE NOCASE AND project_id IS NOT NULL
		UNION ALL
		SELECT i.project_id AS pid, y.repo, y.cwd, y.last_seen_at
		FROM agent_sessions y
		JOIN agent_runs r ON r.session_id = y.id
		JOIN issues i ON i.id = r.issue_id
		WHERE y.user_id = ? AND y.worktree = 0 AND y.cwd != '' AND y.machine = ? COLLATE NOCASE
	) s
	GROUP BY s.pid, lower(s.repo), s.cwd
	ORDER BY max(s.last_seen_at) DESC
	LIMIT 500`

func (s *Service) escapeMachinePlaces(ctx context.Context, userID int64, machine string) ([]escape.MachinePlace, error) {
	var out []escape.MachinePlace
	runners, err := s.ownerRunners(ctx, userID)
	if err != nil || len(runners) == 0 {
		return out, err
	}
	var matching []*Runner
	for _, r := range runners {
		if strings.EqualFold(r.Name, machine) {
			matching = append(matching, r)
		}
	}
	if len(matching) == 0 {
		return out, nil
	}
	rows, err := s.db.R.QueryContext(ctx, escapeMachinePlacesSQL, userID, machine, userID, machine)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var pid int64
		var repo, cwd string
		if err := rows.Scan(&pid, &repo, &cwd); err != nil {
			return nil, err
		}
		dir, ok := cleanDir(cwd)
		if !ok {
			continue
		}
		needs := jobNeeds{dir: dir}
		allowed := false
		for _, r := range matching {
			if runnerCanTake(r, needs) {
				allowed = true
				break
			}
		}
		if !allowed {
			continue
		}
		out = append(out, escape.MachinePlace{ProjectID: pid, Repo: strings.TrimSpace(repo), Dir: dir})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

const botScreenCacheMax = 4096

type botScreenCacheEntry struct {
	why       string
	transient bool
	storedAt  time.Time
	expiresAt time.Time
}

// botScreenCache is a bounded, mutex-guarded cache for botTextScreen verdicts.
// Eviction is atomic and prunes expired entries before evicting the oldest
// non-transient entry so active transient-error rate-limit backoffs survive
// bursts of distinct texts, and every cached verdict (including clears) has a
// bounded TTL (WP-2710, c12917, c12920). Each Clear bumps a generation so a
// screen that was already waiting on a model when the provider or screen
// configuration changed cannot re-store its verdict afterwards (audit 7492.3).
type botScreenCache struct {
	mu      sync.Mutex
	entries map[string]botScreenCacheEntry
	gen     uint64
}

func (c *botScreenCache) get(key string, now time.Time) (botScreenCacheEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		return botScreenCacheEntry{}, false
	}
	if !e.expiresAt.IsZero() && !now.Before(e.expiresAt) {
		delete(c.entries, key)
		return botScreenCacheEntry{}, false
	}
	return e, true
}

// generation returns the cache's current generation. Read it before the
// model call; a Clear between then and put drops the verdict instead of
// resurrecting one made against a stale backend.
func (c *botScreenCache) generation() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gen
}

func (c *botScreenCache) put(key string, e botScreenCacheEntry, now time.Time, gen uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if gen != c.gen {
		// The cache was cleared (provider, model or screen configuration
		// changed) after this verdict was computed; storing it would serve
		// a stale answer for the full TTL (audit 7492.3).
		return
	}
	if c.entries == nil {
		c.entries = make(map[string]botScreenCacheEntry)
	}
	if _, exists := c.entries[key]; !exists && len(c.entries) >= botScreenCacheMax {
		for k, v := range c.entries {
			if !v.expiresAt.IsZero() && !now.Before(v.expiresAt) {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= botScreenCacheMax {
			var evictKey string
			var evictAt time.Time
			evictTransient := true
			for k, v := range c.entries {
				if evictKey == "" ||
					(evictTransient && !v.transient) ||
					(evictTransient == v.transient && v.storedAt.Before(evictAt)) {
					evictKey, evictAt, evictTransient = k, v.storedAt, v.transient
				}
			}
			if evictKey != "" {
				delete(c.entries, evictKey)
			}
		}
	}
	e.storedAt = now
	c.entries[key] = e
}

// Clear drops all cached bot-text screening verdicts (for example when the
// safety-screen model or provider configuration changes). In-flight verdicts
// computed against the old configuration are dropped on put by the generation
// bump, not re-stored.
func (c *botScreenCache) Clear() {
	c.mu.Lock()
	c.entries = nil
	c.gen++
	c.mu.Unlock()
}
