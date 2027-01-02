package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"path"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/lazyre"
	"git.jmann.me/claude/waypoint/internal/sandbox"
)

const (
	runnerOnlineFor = 90 * time.Second
	runnerMaxWait   = 30 * time.Second
	runnerLostGrace = 20 * time.Second
	// A job Waypoint ended that its runner still lists as running is one the
	// runner wasn't told about (it prints nothing, so no log upload carried the
	// word): it is told to stop after this. Longer than a held poll, whose
	// list is as old as the poll, so a job that ended in the meantime isn't
	// taken for one (WP-870).
	runnerEndedGrace  = runnerMaxWait + 15*time.Second
	runnerEndedMax    = 200
	runnerExpireAfter = 5 * time.Minute
	runnerQueuedFor   = 24 * time.Hour
	// A job Claude quota holds outlasts runnerQueuedFor, but not this: the
	// longest quota window, a week, and a day for a runner to take it.
	runnerHeldFor     = 8 * 24 * time.Hour
	runnerKeepJobs    = 30 * 24 * time.Hour
	maxRunnersPerUser = 50
)

// Names of the coding-agent CLIs a runner can report (AgentJob.CLI).
var runnerCLIs = []string{"claude", "codex", "opencode", "cursor", "antigravity"}

// RunnerCLI is an agent CLI found on a runner's machine.
type RunnerCLI struct {
	Name     string        `json:"name"`
	Version  string        `json:"version,omitempty"`
	SignedIn *bool         `json:"signed_in"` // nil: the CLI can't say
	Detail   string        `json:"detail,omitempty"`
	Models   []RunnerModel `json:"models,omitempty"`
}

// Runner is one machine's `wp runner`.
type Runner struct {
	ID          int64       `json:"id"`
	Owner       UserRef     `json:"owner"`
	Name        string      `json:"name"`
	Hostname    string      `json:"hostname"`
	OS          string      `json:"os"`
	Arch        string      `json:"arch"`
	Version     string      `json:"version"`
	Labels      []string    `json:"labels"`
	AllowedDirs []string    `json:"allowed_dirs"`
	CLIs        []RunnerCLI `json:"clis"`
	Features    []string    `json:"features"` // what its wp reports it can do: "confine", "autopilot"
	MaxJobs     int         `json:"max_jobs"`
	Online      bool        `json:"online"`
	LastSeenAt  *time.Time  `json:"last_seen_at"`
	Running     int         `json:"running"` // jobs on it now
	// Capacity is what it last said about its machine's load (WP-366).
	Capacity  *RunnerCapacity `json:"capacity,omitempty"`
	CreatedAt time.Time       `json:"created_at"`
	// WorkDir is where it makes its jobs' worktrees, each removed when its
	// job ends; "" from a wp too old to say (WP-2279).
	WorkDir string `json:"work_dir,omitempty"`
	online  bool
}

// RunnerRegistration is what a runner reports about itself.
type RunnerRegistration struct {
	Name        string          `json:"name"`
	Hostname    string          `json:"hostname"`
	OS          string          `json:"os"`
	Arch        string          `json:"arch"`
	Version     string          `json:"version"`
	Labels      []string        `json:"labels"`
	AllowedDirs []string        `json:"allowed_dirs"`
	WorkDir     string          `json:"work_dir,omitempty"`
	CLIs        []RunnerCLI     `json:"clis"`
	Features    []string        `json:"features"`
	MaxJobs     int             `json:"max_jobs"`
	T3Models    []RunnerT3Model `json:"t3_models,omitempty"`
	ModelRates  []ModelPrice    `json:"model_rates,omitempty"`
}

// Features a runner's wp may report at registration.
const FeatureConfine = "confine"

// FeatureAutopilot: the runner's wp runs autopilot jobs (WP-ADR9).
const FeatureAutopilot = "autopilot"

// FeatureAutopilotStart: the runner's wp can start a session of autopilot's
// own in tmux, and tmux is there (WP-ADR72).
const FeatureAutopilotStart = "autopilot_start"

// FeatureAutopilotT3: the runner's wp can start a T3 Code thread for autopilot
// (t3 CLI is installed, WP-2241).
const FeatureAutopilotT3 = "autopilot_t3"

// FeatureAudit: the runner's wp runs audit jobs, with the change's diff in
// the prompt (WP-348), a period's start found from a time and the diff
// limited to paths (WP-548). A wp from before WP-548 says "audit" and would
// read a recent-changes audit as the whole repository, so it gets none.
const FeatureAudit = "audit-scope"

// FeatureAutopilotReview: the runner's wp runs autopilot's adversarial
// review rounds (compact, then the review prompt) (WP-285).
const FeatureAutopilotReview = "autopilot_review"

// FeatureRequestLane: the runner's wp runs a request's jobs in a lane of
// their own, which its load governor never holds (LaneRequest, WP-503).
const FeatureRequestLane = "request_lane"

// FeatureMessageLane: the runner's wp types inbox messages in a lane of
// their own, which shares its slots with nothing and its load governor
// never holds (LaneMessage, WP-886).
const FeatureMessageLane = "message_lane"

// FeatureAgentLane: the runner's wp runs agent jobs (JobAgent) in a lane of
// their own, ceilinged by --max-agents, and counts one toward its heavy limit
// only while a command of it holds a test slot (LaneAgent, WP-1915).
const FeatureAgentLane = "agent_lane"

// FeatureLightLane: the runner's wp runs reviews and audits in a lane of
// their own, ceilinged at LightLaneSlots and stopped only by short memory,
// beside its heavy jobs rather than sharing --max-jobs and the load governor
// with them (LaneLight, WP-1943).
const FeatureLightLane = "light_lane"

// FeatureGatewayAudit: the runner's wp runs an audit whose model is the
// LLM gateway's (GatewayCLI): it sends its checkout through Waypoint to an
// agent task there, and needs no CLI of its own for it (WP-617). A wp from
// before WP-1187 says "gateway_audit" and knows the entry by its old name,
// so it gets none.
const FeatureGatewayAudit = "gateway_agent"

// FeatureGatewayLane: the runner's wp runs audits through the gateway in a
// lane of their own, beside --max-jobs, which its load governor never holds
// (LaneGateway, WP-1064).
const FeatureGatewayLane = "gateway_lane"

// FeatureTaskKickoff: the runner's wp starts a task session with the task's
// wp next answer as its first prompt, made as autopilot makes its own
// (SessionJob.Kickoff, WP-1037).
const FeatureTaskKickoff = "task_kickoff"

// FeatureWorkClock: the runner's wp stops an agent job at its work limit
// (AgentJob.WorkTimeout), leaving its commands' waits for a test slot out.
// One without it gets the work limit as the job's whole limit at the claim,
// as before WP-1618.
const FeatureWorkClock = "work_clock"

// FeatureTieredHelpers: the runner's wp supports tiered panel checks (per-check
// model overrides, two-stage extract->judge, propose->judge, and aggregator cap;
// WP-2068).
const FeatureTieredHelpers = "tiered_helpers"

// FeatureStaggerDrain: the runner's wp coordinates upgrade drains with the
// server via want_drain / hold_drain on POST /api/v1/runner/poll (WP-2154).
const FeatureStaggerDrain = "stagger_drain"

// FeatureEscalatedModel: the runner's wp tells its quota guard of a job whose
// model Waypoint raised (AgentJob.EscalatedFrom, WP-2405). An older one's
// guard would stop the job for spending on a dear model, so a job it claims
// keeps its own.
const FeatureEscalatedModel = "escalated_model"

// FeatureOpenLLMs: the runner's wp has OpenLLMs configured (local URL + API key
// or Waypoint server OpenLLMs proxy via FeatureOpenLLMsProxy) and supports
// capability-bar routing (routing.weakest / routing.paid) for opencode-backed
// openllms/* jobs and audit helpers (WP-2538, WP-3057).
const FeatureOpenLLMs = "openllms"

// FeatureOpenLLMsProxy: the runner's wp can proxy opencode/openllms/* jobs
// through Waypoint server's authenticated OpenLLMs proxy
// (/api/v1/runner/jobs/{id}/openllms/*) without local OpenLLMs credentials
// (WP-3057).
const FeatureOpenLLMsProxy = "openllms_proxy"

// FeatureGatewayHelpers: the runner's wp can run provider-agnostic OpenLLMs
// audit helpers through Waypoint server's authenticated OpenLLMs gateway proxy
// (POST /api/v1/runner/jobs/{id}/gateway/chat) without needing local opencode
// or local OpenLLMs credentials (WP-2742).
const FeatureGatewayHelpers = "gateway_helpers"

// FeatureUnreported: the runner's wp honours AgentJob.Unreported by setting
// WAYPOINT_RUNNER_UNREPORTED so the job's CLI hooks do not report its session
// (and its last message, which may carry server-wide telemetry) to the project.
const FeatureUnreported = "unreported"

// FeatureReviewDiff: the runner's wp writes AgentJob.ReviewDiff into
// `.waypoint-review/` inside a read-only review checkout so one agentic review
// session can inspect PR diffs larger than the inline prompt cap (WP-2862).
const FeatureReviewDiff = "review_diff"

var runnerFeatures = []string{FeatureEscalatedModel, FeatureUnreported, FeatureWorkClock, FeatureConfine, FeatureReviewDiff, FeatureAutopilot, FeatureAutopilotStart, FeatureAutopilotT3, FeatureT3Message, FeatureTmuxMessage, FeatureAudit, FeatureAutopilotReview, FeatureRequestLane, FeatureMessageLane, FeatureGatewayAudit, FeatureGatewayLane, FeatureSandboxDrill, FeatureTaskKickoff, FeatureObjective, FeatureAgentLane, FeatureLightLane, FeatureTieredHelpers, FeatureStaggerDrain, FeatureOpenLLMs, FeatureOpenLLMsProxy, FeatureGatewayHelpers}

// runnerState is the Service's in-memory part of runners: a broadcast that
// wakes held polls, and when each job's last live update went out.
type runnerState struct {
	mu                 sync.Mutex
	wake               chan struct{}
	lastEmit           map[int64]time.Time
	gatewayHelperCalls map[int64]int
	openLLMsProxyCalls map[int64]int
	pruned             time.Time
	capacity           map[int64]RunnerCapacity
	drainLeases        map[int64]drainLease
	claimBeforeWrite   func(attempt int) // test-only hook before claimRunnerJob enters s.write
}

// drainLease records which runner of an owner currently holds permission to
// drain for an upgrade, so a multi-runner fleet staggers drains instead of
// freezing all runners at once (WP-2154).
type drainLease struct {
	runnerID int64
	at       time.Time
}

// releaseDrainLease drops ownerID's drain lease when runnerID holds it.
func (s *Service) releaseDrainLease(ownerID, runnerID int64) bool {
	s.runners.mu.Lock()
	defer s.runners.mu.Unlock()
	lease, ok := s.runners.drainLeases[ownerID]
	if !ok || lease.runnerID != runnerID {
		return false
	}
	delete(s.runners.drainLeases, ownerID)
	return true
}

// kickRunners wakes every held poll to look for work again.
func (s *Service) kickRunners() {
	s.runners.mu.Lock()
	if s.runners.wake != nil {
		close(s.runners.wake)
		s.runners.wake = nil
	}
	s.runners.mu.Unlock()
}

// runnerWake is the channel the next kick closes.
func (s *Service) runnerWake() <-chan struct{} {
	s.runners.mu.Lock()
	defer s.runners.mu.Unlock()
	if s.runners.wake == nil {
		s.runners.wake = make(chan struct{})
	}
	return s.runners.wake
}

var winDrive = lazyre.New(`^[A-Za-z]:[\\/]`)

// cleanDir normalises an absolute directory a runner reports or a job names:
// slash separated, no "..", no trailing slash, Windows drive letters upper
// case. ok is false for anything relative, odd or empty.
func cleanDir(p string) (string, bool) {
	p = strings.TrimSpace(p)
	if p == "" || len(p) > 512 || strings.ContainsRune(p, 0) {
		return "", false
	}
	win := winDrive.MatchString(p)
	if win {
		p = strings.ReplaceAll(p, `\`, "/")
	} else if !strings.HasPrefix(p, "/") {
		return "", false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return "", false
		}
	}
	c := path.Clean(p)
	if win {
		c = strings.ToUpper(c[:1]) + c[1:]
		if len(c) == 2 {
			c += "/"
		}
	}
	return c, true
}

// isRootDir: "/" or "C:/", which no one may allow whole.
func isRootDir(c string) bool { return c == "/" || (winDrive.MatchString(c) && len(c) == 3) }

// dirInside reports whether dir is allowed or below it (both cleaned).
func dirInside(dir, allowed string) bool {
	win := winDrive.MatchString(dir)
	if win != winDrive.MatchString(allowed) {
		return false
	}
	if win {
		dir, allowed = strings.ToLower(dir), strings.ToLower(allowed)
	}
	if dir == allowed {
		return true
	}
	return strings.HasPrefix(dir, strings.TrimRight(allowed, "/")+"/")
}

// dirAllowed is whether dir, cleaned first (a Windows session's cwd arrives
// with backslashes), is inside any allowed directory.
func dirAllowed(dir string, allowed []string) bool {
	if c, ok := cleanDir(dir); ok {
		dir = c
	}
	return slices.ContainsFunc(allowed, func(a string) bool { return dirInside(dir, a) })
}

var labelRE = lazyre.New(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,39}$`)

func cleanWord(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.TrimSpace(s))
	if r := []rune(s); len(r) > n {
		s = string(r[:n])
	}
	return s
}

func (r *RunnerRegistration) clean() error {
	r.Name = cleanWord(r.Name, 60)
	if r.Name == "" {
		return invalid("a runner needs a name")
	}
	r.Hostname, r.OS, r.Arch, r.Version = cleanWord(r.Hostname, 100), cleanWord(r.OS, 40), cleanWord(r.Arch, 40), cleanWord(r.Version, 80)
	if len(r.Labels) > 20 {
		return invalid("a runner can have at most 20 labels")
	}
	labels := []string{}
	for _, l := range r.Labels {
		l = strings.TrimSpace(l)
		if !labelRE.MatchString(l) {
			return invalid("label %q: use letters, digits and . _ : - (up to 40)", l)
		}
		if !slices.Contains(labels, l) {
			labels = append(labels, l)
		}
	}
	r.Labels = labels
	if len(r.AllowedDirs) > 50 {
		return invalid("a runner can allow at most 50 directories")
	}
	dirs := []string{}
	for _, d := range r.AllowedDirs {
		c, ok := cleanDir(d)
		if !ok {
			return invalid("allowed directory %q must be an absolute path without ..", d)
		}
		if isRootDir(c) {
			return invalid("allow a projects folder, not the whole disk (%s)", c)
		}
		if !slices.Contains(dirs, c) {
			dirs = append(dirs, c)
		}
	}
	r.AllowedDirs = dirs
	if w, ok := cleanDir(r.WorkDir); ok && !isRootDir(w) {
		r.WorkDir = w
	} else {
		r.WorkDir = ""
	}
	clis := make([]RunnerCLI, 0, len(runnerCLIs))
	for _, c := range r.CLIs {
		if !slices.Contains(runnerCLIs, c.Name) || slices.ContainsFunc(clis, func(k RunnerCLI) bool { return k.Name == c.Name }) {
			continue
		}
		var models []RunnerModel
		if len(c.Models) > 0 {
			seenM := map[string]bool{}
			for _, m := range c.Models {
				id := strings.TrimSpace(m.ID)
				if id == "" || len(id) > 120 || !modelRE.MatchString(id) || seenM[id] {
					continue
				}
				seenM[id] = true
				models = append(models, RunnerModel{ID: id, Label: cleanWord(m.Label, 120), Default: m.Default})
				if len(models) >= 64 {
					break
				}
			}
		}
		clis = append(clis, RunnerCLI{Name: c.Name, Version: cleanWord(c.Version, 80), SignedIn: c.SignedIn, Detail: cleanWord(c.Detail, 200), Models: models})
	}
	r.CLIs = clis
	feats := []string{}
	for _, f := range r.Features {
		if slices.Contains(runnerFeatures, f) && !slices.Contains(feats, f) {
			feats = append(feats, f)
		}
	}
	r.Features = feats
	if r.MaxJobs <= 0 {
		r.MaxJobs = 1
	}
	r.MaxJobs = min(r.MaxJobs, MaxRunnerJobs)
	return nil
}

// runnerActor checks that a person (not an agent, not a read-only token) is
// acting: runners run commands on a machine, so an agent can't be one.
func runnerActor(a *Actor) error {
	if err := a.CanWrite(); err != nil {
		return err
	}
	if a.User.ID == 0 || a.Automation != nil {
		return ErrForbidden
	}
	if a.IsAgent() {
		return invalid("a runner signs in as you, not as an agent: run wp auth login with --agent none")
	}
	return nil
}

const runnerCols = `r.id, r.owner_id, u.username, u.display_name, u.avatar_version, r.name, r.hostname, r.os, r.arch, r.version, r.labels, r.allowed_dirs, r.work_dir, r.clis, r.features, r.max_jobs, r.online, r.last_seen_at, r.created_at,
	(SELECT count(*) FROM runner_jobs j WHERE j.runner_id = r.id AND j.state = 'running')`

func (s *Service) scanRunner(row interface{ Scan(...any) error }) (*Runner, error) {
	var r Runner
	var disp string
	var avatar int64
	var labels, dirs, clis, features string
	var seen sql.NullInt64
	var created int64
	if err := row.Scan(&r.ID, &r.Owner.ID, &r.Owner.Username, &disp, &avatar, &r.Name, &r.Hostname, &r.OS, &r.Arch, &r.Version, &labels, &dirs, &r.WorkDir, &clis, &features, &r.MaxJobs, &r.online, &seen, &created, &r.Running); err != nil {
		return nil, err
	}
	r.Owner.DisplayName = disp
	if disp == "" {
		r.Owner.DisplayName = r.Owner.Username
	}
	r.Owner.AvatarURL = avatarURL(r.Owner.ID, avatar)
	r.Labels, r.AllowedDirs, r.CLIs = []string{}, []string{}, []RunnerCLI{}
	_ = json.Unmarshal([]byte(labels), &r.Labels)
	_ = json.Unmarshal([]byte(dirs), &r.AllowedDirs)
	_ = json.Unmarshal([]byte(clis), &r.CLIs)
	r.Features = []string{}
	_ = json.Unmarshal([]byte(features), &r.Features)
	r.CreatedAt = msTime(created)
	if seen.Valid {
		t := msTime(seen.Int64)
		r.LastSeenAt = &t
		r.Online = s.nowMS()-seen.Int64 < runnerOnlineFor.Milliseconds()
	}
	if r.Online {
		r.Capacity = s.capacityOf(r.ID)
	}
	return &r, nil
}

func (s *Service) runnerByID(ctx context.Context, q queryer, id int64) (*Runner, error) {
	r, err := s.scanRunner(q.QueryRowContext(ctx, `SELECT `+runnerCols+` FROM runners r JOIN users u ON u.id = r.owner_id WHERE r.id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notFound("runner")
	}
	if err != nil {
		return nil, err
	}
	if runnerNeedsOpenLLMsProxy(r) {
		applyOpenLLMsProxyFeature(r, s.hasOpenLLMsProxyQ(ctx, q))
	}
	return r, nil
}

// openLLMsProxyLLM is implemented by httpLLM to forward streaming
// OpenAI-compatible requests to the server's configured LLM gateway.
type openLLMsProxyLLM interface {
	OpenLLMsProxy(ctx context.Context, p *AIProvider, method, subPath, accept string, body []byte) (*http.Response, error)
}

func runnerHasOpencode(r *Runner) bool {
	return r != nil && slices.ContainsFunc(r.CLIs, func(c RunnerCLI) bool { return c.Name == "opencode" })
}

func runnerNeedsOpenLLMsProxy(r *Runner) bool {
	return runnerHasOpencode(r) && slices.Contains(r.Features, FeatureOpenLLMsProxy) && !slices.Contains(r.Features, FeatureOpenLLMs)
}

// HasOpenLLMsProxy reports whether Waypoint server has an OpenAI-compatible
// LLM gateway configured and can proxy opencode/openllms/* runner jobs
// without requiring local OpenLLMs credentials on the runner (WP-3057, c13108).
func (s *Service) HasOpenLLMsProxy(ctx context.Context, actor *Actor) (bool, error) {
	if err := actor.Need(PermRunnersHost); err != nil {
		return false, err
	}
	if err := runnerActor(actor); err != nil {
		return false, err
	}
	return s.hasOpenLLMsProxyQ(ctx, s.db.R), nil
}

func (s *Service) hasOpenLLMsProxyQ(ctx context.Context, q queryer) bool {
	if _, ok := s.LLM.(openLLMsProxyLLM); !ok {
		return false
	}
	// Literal setting keys keep runner below gateway in internal/coremap/groups.txt
	// (WP-ADR151) while resolving gateway readiness in a single SQL query (audit #7487.17, #7487.20).
	// OpenLLMs proxying requires both "routes" (named openllms/* routes like code/free)
	// and "routing" (paid="never"/weakest/priority/families enforcement).
	var id int64
	var kind, baseURL, exts string
	err := q.QueryRowContext(ctx, `SELECT a.id, a.kind, a.base_url,
		coalesce((SELECT value FROM server_settings WHERE key = 'llm_gateway_extensions'), '')
		FROM server_settings p
		JOIN ai_providers a ON a.id = CAST(p.value AS INTEGER)
		WHERE p.key = 'llm_gateway_provider'`).Scan(&id, &kind, &baseURL, &exts)
	if err != nil || id == 0 || kind != "openai" || strings.TrimSpace(baseURL) == "" {
		return false
	}
	var hasRoutes, hasRouting bool
	for x := range strings.SplitSeq(exts, ",") {
		switch strings.TrimSpace(x) {
		case "routes":
			hasRoutes = true
		case "routing":
			hasRouting = true
		}
	}
	return hasRoutes && hasRouting
}

// applyOpenLLMsProxyFeature grants effective FeatureOpenLLMs to a runner that
// has opencode installed and advertises FeatureOpenLLMsProxy when Waypoint
// server has an OpenLLMs gateway configured (WP-3057).
func applyOpenLLMsProxyFeature(r *Runner, serverProxy bool) {
	if !serverProxy || !runnerNeedsOpenLLMsProxy(r) {
		return
	}
	r.Features = append(r.Features, FeatureOpenLLMs)
}

// RegisterRunner records the machine the caller's `wp runner` runs on (the
// same name for the same person is the same runner) and marks it online.
func (s *Service) RegisterRunner(ctx context.Context, actor *Actor, reg RunnerRegistration) (*Runner, error) {
	if err := actor.Need(PermRunnersHost); err != nil {
		return nil, err
	}
	if err := runnerActor(actor); err != nil {
		return nil, err
	}
	if err := reg.clean(); err != nil {
		return nil, err
	}
	labels, _ := json.Marshal(reg.Labels)
	dirs, _ := json.Marshal(reg.AllowedDirs)
	clis, _ := json.Marshal(reg.CLIs)
	features, _ := json.Marshal(reg.Features)
	var id int64
	err := s.write(ctx, actor, func(t *tx) error {
		now := s.nowMS()
		wasOnline := false
		err := t.QueryRowContext(ctx, `SELECT id, online FROM runners WHERE owner_id = ? AND name = ?`, actor.User.ID, reg.Name).Scan(&id, &wasOnline)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			var n int
			if err := t.QueryRowContext(ctx, `SELECT count(*) FROM runners WHERE owner_id = ?`, actor.User.ID).Scan(&n); err != nil {
				return err
			}
			if n >= maxRunnersPerUser {
				return invalid("you have %d runners already; remove some in Settings → Runners", n)
			}
			res, err := t.ExecContext(ctx, `INSERT INTO runners(owner_id, name, hostname, os, arch, version, labels, allowed_dirs, work_dir, clis, features, max_jobs, online, last_seen_at, created_at)
				VALUES (?,?,?,?,?,?,?,?,?,?,?,?,1,?,?)`, actor.User.ID, reg.Name, reg.Hostname, reg.OS, reg.Arch, reg.Version, string(labels), string(dirs), reg.WorkDir, string(clis), string(features), reg.MaxJobs, now, now)
			if err != nil {
				return err
			}
			id, _ = res.LastInsertId()
			// Defensively drop any stale rows if SQLite reused a removed runner ID.
			if _, err := t.ExecContext(ctx, `DELETE FROM discovered_models WHERE runner_id = ?`, id); err != nil {
				return err
			}
		case err != nil:
			return err
		default:
			if _, err := t.ExecContext(ctx, `UPDATE runners SET hostname = ?, os = ?, arch = ?, version = ?, labels = ?, allowed_dirs = ?, work_dir = ?, clis = ?, features = ?, max_jobs = ?, online = 1, last_seen_at = ? WHERE id = ?`,
				reg.Hostname, reg.OS, reg.Arch, reg.Version, string(labels), string(dirs), reg.WorkDir, string(clis), string(features), reg.MaxJobs, now, id); err != nil {
				return err
			}
		}
		var t3Ptr *[]RunnerT3Model
		if reg.T3Models != nil {
			m := reg.T3Models
			t3Ptr = &m
		}
		if err := s.recordRunnerDiscoveryTx(ctx, t, id, reg.CLIs, t3Ptr, now); err != nil {
			return err
		}
		if !wasOnline {
			t.emit(runnerStatus(id, reg.Name, actor.User.ID, true))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(reg.ModelRates) > 0 && actor.IsAdmin() {
		if _, err := s.upsertAutoModelPrices(ctx, "runner", reg.ModelRates); err != nil && ctx.Err() == nil {
			s.log.WarnContext(ctx, "sync runner model rates", "runner", id, "err", err)
		}
	}
	s.clearCapacity(id)
	s.releaseDrainLease(actor.User.ID, id)
	s.kickRunners()
	return s.runnerByID(ctx, s.db.R, id)
}

func runnerStatus(id int64, name string, owner int64, online bool) *Event {
	return &Event{Kind: EvRunnerStatus, UserID: owner, Data: map[string]any{"runner": id, "name": name, "owner": owner, "online": online}}
}

// ListRunners lists the caller's runners; all (admins only) lists everyone's.
func (s *Service) ListRunners(ctx context.Context, actor *Actor, all bool) ([]*Runner, error) {
	if actor == nil || actor.User == nil {
		return nil, ErrUnauthorized
	}
	q, args := ` WHERE r.owner_id = ?`, []any{actor.User.ID}
	if all {
		if !actor.IsAdmin() {
			return nil, ErrForbidden
		}
		q, args = ``, nil
	}
	// #nosec G202 -- q is one of two fixed clauses; the owner is bound
	rows, err := s.db.R.QueryContext(ctx, `SELECT `+runnerCols+` FROM runners r JOIN users u ON u.id = r.owner_id`+q+` ORDER BY r.name COLLATE NOCASE, r.id`, args...)
	if err != nil {
		return nil, err
	}
	out := []*Runner{}
	for rows.Next() {
		r, err := s.scanRunner(rows)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	if slices.ContainsFunc(out, runnerNeedsOpenLLMsProxy) {
		hasProxy := s.hasOpenLLMsProxyQ(ctx, s.db.R)
		for _, r := range out {
			applyOpenLLMsProxyFeature(r, hasProxy)
		}
	}
	return out, nil
}

// GetRunner returns one runner: its owner's, or any for an admin.
func (s *Service) GetRunner(ctx context.Context, actor *Actor, id int64) (*Runner, error) {
	if actor == nil || actor.User == nil {
		return nil, ErrUnauthorized
	}
	r, err := s.runnerByID(ctx, s.db.R, id)
	if err != nil {
		return nil, err
	}
	if r.Owner.ID != actor.User.ID && !actor.IsAdmin() {
		return nil, notFound("runner")
	}
	return r, nil
}

// DeleteRunner removes a runner. What was waiting for it is cancelled and
// what it was running fails; finished jobs keep their record.
func (s *Service) DeleteRunner(ctx context.Context, actor *Actor, id int64) error {
	if err := actor.CanWrite(); err != nil {
		return err
	}
	if actor.IsAgent() || actor.Automation != nil {
		return ErrForbidden
	}
	r, err := s.GetRunner(ctx, actor, id)
	if err != nil {
		return err
	}
	err = s.write(ctx, actor, func(t *tx) error {
		// Unpin queued warm-resume audit jobs targeting this runner so another
		// online runner can claim them instead of cancelling the audit (WP-2839).
		if _, err := t.ExecContext(ctx, `UPDATE runner_jobs SET target_runner_id = NULL WHERE state = 'queued' AND kind = ? AND source = ? AND target_runner_id = ?`,
			JobAudit, auditSource, id); err != nil {
			return err
		}
		rows, err := t.QueryContext(ctx, `SELECT id, state FROM runner_jobs WHERE state IN ('queued','running') AND (runner_id = ? OR target_runner_id = ?)`, id, id)
		if err != nil {
			return err
		}
		type open struct {
			id    int64
			state string
		}
		var jobs []open
		for rows.Next() {
			var o open
			if err := rows.Scan(&o.id, &o.state); err != nil {
				rows.Close()
				return err
			}
			jobs = append(jobs, o)
		}
		rows.Close()
		for _, o := range jobs {
			state, msg := "cancelled", "The runner was removed."
			if o.state == "running" {
				state = "failed"
			}
			if err := t.finishRunnerJob(ctx, o.id, state, nil, nil, msg); err != nil {
				return err
			}
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM discovered_models WHERE runner_id = ?`, id); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM runners WHERE id = ?`, id); err != nil {
			return err
		}
		if r.Online {
			t.emit(runnerStatus(id, r.Name, r.Owner.ID, false))
		}
		t.audit(AuditEntry{Action: "runner.remove", Category: AuditSettings, TargetType: "runner", TargetID: id, Target: r.Name, Detail: "removed the runner " + r.Name + " of " + r.Owner.Username})
		return nil
	})
	if err == nil {
		s.clearCapacity(id)
		s.releaseDrainLease(r.Owner.ID, id)
	}
	s.kickRunners()
	return err
}

// RunnerPoll is a runner asking for work (and saying it's alive).
type RunnerPoll struct {
	Runner int64 `json:"runner"`
	// Running lists the jobs the runner is working on; any other job the
	// server thinks it holds was lost (the runner restarted), and one of
	// these the server has ended is in the answer's Cancel.
	Running []int64 `json:"running"`
	// Free is how many more jobs it can take now (default 1).
	Free *int `json:"free"`
	// CLIs re-reports the agent CLIs found and signed in.
	CLIs *[]RunnerCLI `json:"clis"`
	// Wait is how many seconds to hold the poll (at most 30; tests use less).
	Wait *float64 `json:"wait"`
	// Lanes are the kinds of job it takes now (LaneHeavy, LaneLight,
	// LaneRequest, LaneMessage, LaneGateway, LaneAgent); nil (an older runner): any
	// (WP-366, WP-503).
	Lanes []string `json:"lanes"`
	// Capacity is how busy its machine is and what it takes because of it.
	Capacity *RunnerCapacity `json:"capacity"`
	// Sandbox re-reports the machine's sandbox helper (WP-418).
	Sandbox *sandbox.Report `json:"sandbox"`
	// SandboxDone says how the helper actions it was handed went (WP-448).
	SandboxDone []RunnerSandboxResult `json:"sandbox_done,omitempty"`
	// WantDrain says the runner has an updated wp on disk past its wait and is
	// asking to stop taking new jobs until its running work finishes (WP-2154).
	WantDrain bool `json:"want_drain,omitempty"`
	// T3Models re-reports the runner's live T3 Code model manifest when changed (WP-2677).
	T3Models *[]RunnerT3Model `json:"t3_models,omitempty"`
	// ModelRates reports discovered model pricing rates when changed (WP-2677).
	ModelRates []ModelPrice `json:"model_rates,omitempty"`
}

// RunnerWork is what a poll returns: a job to start, and jobs to kill.
type RunnerWork struct {
	Job    *RunnerClaim `json:"job"`
	Cancel []int64      `json:"cancel"`
	// Sandbox are actions for the machine's sandbox helper that a person
	// asked for (WP-448), each with its signed spec.
	Sandbox []RunnerSandboxOp `json:"sandbox,omitempty"`
	// HoldDrain tells a runner that wants to drain to keep taking jobs because
	// another online runner of the same owner is already draining (WP-2154).
	HoldDrain bool `json:"hold_drain,omitempty"`
}

// RunnerClaim is a job handed to a runner.
type RunnerClaim struct {
	ID      int64           `json:"id"`
	Kind    string          `json:"kind"`
	Title   string          `json:"title"`
	Input   json.RawMessage `json:"input"`
	Timeout int             `json:"timeout"` // seconds
	// Token is the job's own Waypoint token, for the jobs that run wp
	// (WP-418): the runner hands it to them instead of its own.
	Token string `json:"token,omitempty"`
	// Sandbox is the signed spec the runner hands its sandbox helper
	// before the job starts (WP-418); only where the helper is ready.
	Sandbox *sandbox.Signed `json:"sandbox,omitempty"`
	// Sessions are start specs for the job's Contained sessions, in the
	// order it runs them: so far only the escape drill's (WP-473).
	Sessions []*sandbox.Signed `json:"sessions,omitempty"`
	// Lane is the lane of the poll's it was taken in (WP-503): the runner
	// counts it there.
	Lane string `json:"lane,omitempty"`
	// Launch is the owner's session settings (WP-1265), for the jobs that
	// start or restart a Claude Code session; the runner picks the set for
	// the session's repo.
	Launch *SessionPrefs `json:"launch,omitempty"`
}

// launchesSession says whether a job of kind starts Claude Code sessions.
func launchesSession(kind string) bool {
	return kind == JobAutopilot || kind == JobAutopilotStart || kind == JobSession
}

// ErrRunnerRemoved means a polling runner's row does not exist for the caller
// (deleted in Waypoint or not owned by them). Mapped to HTTP 404 with JSON
// code "runner_removed" so current runners distinguish confirmed removal from
// transient/proxy 404s, pre-change runners still stop on 404, and non-owners
// cannot distinguish missing IDs from other users' runners (WP-2227).
var ErrRunnerRemoved = kernel.NotFound("runner")

// pollRunnerByID loads a polling runner owned by ownerID, mapping a missing or
// foreign row to ErrRunnerRemoved while letting transient DB/context errors
// propagate untouched (WP-2227).
func (s *Service) pollRunnerByID(ctx context.Context, id, ownerID int64) (*Runner, error) {
	r, err := s.runnerByID(ctx, s.db.R, id)
	if err != nil {
		if errors.Is(err, kernel.ErrNotFound) {
			return nil, ErrRunnerRemoved
		}
		return nil, err
	}
	if r.Owner.ID != ownerID {
		return nil, ErrRunnerRemoved
	}
	return r, nil
}

// Poll holds up to 30 seconds for a job this runner may take. It is also
// the heartbeat: a runner that polled in the last 90 seconds is online.
func (s *Service) RunnerPoll(ctx context.Context, actor *Actor, in RunnerPoll) (*RunnerWork, error) {
	if err := actor.Need(PermRunnersHost); err != nil {
		return nil, err
	}
	if err := runnerActor(actor); err != nil {
		return nil, err
	}
	r, err := s.pollRunnerByID(ctx, in.Runner, actor.User.ID)
	if err != nil {
		return nil, err
	}
	if err := s.runnerSeen(ctx, actor, r, in); err != nil {
		return nil, err
	}
	if in.CLIs != nil {
		if r, err = s.pollRunnerByID(ctx, r.ID, actor.User.ID); err != nil {
			return nil, err
		}
	}
	free := 1
	if in.Free != nil {
		free = *in.Free
	}
	if in.Lanes != nil && len(in.Lanes) == 0 {
		free = 0
	}
	if in.Capacity != nil {
		c := *in.Capacity
		// The runner says whether its drain keeps the light lane open (it
		// can be open with every light slot busy, which its lanes alone
		// can't show); clean() drops the claim when nothing backs it.
		s.noteCapacity(r.ID, &c)
	} else {
		s.clearCapacity(r.ID)
	}
	storedCap := s.capacityOf(r.ID)
	alreadyDraining := storedCap != nil && storedCap.DrainingFor != ""
	supportsStagger := slices.Contains(r.Features, FeatureStaggerDrain)
	if !supportsStagger && alreadyDraining {
		// An older runner that does not understand hold_drain started draining:
		// wake any newer draining peer immediately so it can yield and keep the
		// fleet serving jobs (WP-2154).
		s.kickRunners()
	}
	wait := runnerMaxWait
	if in.Wait != nil {
		wait = min(max(time.Duration(*in.Wait*float64(time.Second)), 0), runnerMaxWait)
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	var holdDrain bool
	for first := true; ; first = false {
		wake := s.runnerWake()
		if !first {
			if r, err = s.pollRunnerByID(ctx, r.ID, actor.User.ID); err != nil {
				return nil, err
			}
			supportsStagger = slices.Contains(r.Features, FeatureStaggerDrain)
		}
		if supportsStagger && (first || in.WantDrain || alreadyDraining) {
			holdDrain, err = s.coordinateDrain(ctx, r, in.WantDrain, alreadyDraining)
			if err != nil {
				return nil, err
			}
		} else if !supportsStagger && first && !alreadyDraining {
			if s.releaseDrainLease(r.Owner.ID, r.ID) {
				s.kickRunners()
			}
		}
		cancel, err := s.cancelsFor(ctx, r.ID, in.Running)
		if err != nil {
			return nil, err
		}
		ops, err := s.sandboxOpsFor(ctx, actor, r)
		if err != nil {
			return nil, err
		}
		if supportsStagger && in.WantDrain && !alreadyDraining && !holdDrain {
			// Drain permission was just granted: return immediately without
			// handing this runner a new job so it can transition to draining.
			return &RunnerWork{Cancel: cancel, Sandbox: ops}, nil
		}
		if supportsStagger && alreadyDraining && holdDrain {
			// Another runner is also draining (e.g. an older binary that did not
			// request permission): return immediately so this runner can resume
			// taking jobs without waiting out a heartbeat poll.
			return &RunnerWork{Cancel: cancel, Sandbox: ops, HoldDrain: true}, nil
		}
		var claim *RunnerClaim
		if free > 0 && len(cancel) == 0 {
			if claim, err = s.claimRunnerJob(ctx, actor, r, in.Lanes); err != nil {
				return nil, err
			}
		}
		if claim != nil || len(cancel) > 0 || len(ops) > 0 || wait == 0 {
			return &RunnerWork{Job: claim, Cancel: cancel, Sandbox: ops, HoldDrain: holdDrain}, nil
		}
		select {
		case <-wake:
		case <-timer.C:
			return &RunnerWork{Cancel: []int64{}, HoldDrain: holdDrain}, nil
		case <-ctx.Done():
			return &RunnerWork{Cancel: []int64{}, HoldDrain: holdDrain}, nil
		case <-s.bgCtx.Done():
			return &RunnerWork{Cancel: []int64{}, HoldDrain: holdDrain}, nil
		}
	}
}

// coordinateDrain staggers upgrade drains across an owner's online runners so
// a release never freezes the entire fleet at once (WP-2154). When two or more
// runners are online for the same owner, at most one may drain at a time (a
// single online runner always drains normally). Any other online runner that
// already reports DrainingFor (including older wp binaries that do not send
// want_drain) or holds a fresh drain lease causes this runner to keep taking
// jobs (hold=true) until that runner finishes restarting or goes offline.
func (s *Service) coordinateDrain(ctx context.Context, r *Runner, wantDrain, alreadyDraining bool) (bool, error) {
	if !wantDrain && !alreadyDraining {
		if s.releaseDrainLease(r.Owner.ID, r.ID) {
			s.kickRunners()
		}
		return false, nil
	}
	cutoff := s.nowMS() - runnerOnlineFor.Milliseconds()
	rows, err := s.db.R.QueryContext(ctx, `SELECT id FROM runners WHERE owner_id = ? AND id != ? AND last_seen_at >= ?`, r.Owner.ID, r.ID, cutoff)
	if err != nil {
		return false, err
	}
	var others []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return false, err
		}
		others = append(others, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}

	now := s.now()
	s.runners.mu.Lock()
	defer s.runners.mu.Unlock()
	if s.runners.drainLeases == nil {
		s.runners.drainLeases = map[int64]drainLease{}
	}
	yield := func() (bool, error) {
		if lease, ok := s.runners.drainLeases[r.Owner.ID]; ok && lease.runnerID == r.ID {
			delete(s.runners.drainLeases, r.Owner.ID)
		}
		if alreadyDraining {
			if c, ok := s.runners.capacity[r.ID]; ok && c.DrainingFor != "" {
				c.DrainingFor = ""
				c.DrainingLight = false
				s.runners.capacity[r.ID] = c
			}
		}
		return true, nil
	}
	for _, oid := range others {
		if c, ok := s.runners.capacity[oid]; ok && now.Sub(c.At) <= runnerOnlineFor && c.DrainingFor != "" {
			return yield()
		}
	}
	if lease, ok := s.runners.drainLeases[r.Owner.ID]; ok && lease.runnerID != r.ID && now.Sub(lease.at) < runnerOnlineFor {
		return yield()
	}
	s.runners.drainLeases[r.Owner.ID] = drainLease{runnerID: r.ID, at: now}
	return false, nil
}

// runnerSeen stamps the poll, announces coming online, takes a new CLI
// report and fails jobs the runner no longer knows about.
func (s *Service) runnerSeen(ctx context.Context, actor *Actor, r *Runner, in RunnerPoll) error {
	now := s.nowMS()
	var failedLost bool
	err := s.write(ctx, actor, func(t *tx) error {
		var cleanedCLIs []RunnerCLI
		if in.CLIs != nil {
			var reg RunnerRegistration
			reg.Name, reg.CLIs = "x", *in.CLIs
			if err := reg.clean(); err != nil {
				return err
			}
			cleanedCLIs = reg.CLIs
			b, _ := json.Marshal(reg.CLIs)
			if _, err := t.ExecContext(ctx, `UPDATE runners SET clis = ? WHERE id = ?`, string(b), r.ID); err != nil {
				return err
			}
		}
		if cleanedCLIs != nil || in.T3Models != nil {
			if err := s.recordRunnerDiscoveryTx(ctx, t, r.ID, cleanedCLIs, in.T3Models, now); err != nil {
				return err
			}
		}
		if in.Sandbox != nil {
			if err := t.saveSandboxReport(ctx, r.ID, *in.Sandbox); err != nil {
				return err
			}
		}
		if len(in.SandboxDone) > 0 {
			if err := t.finishSandboxOps(ctx, r.ID, in.SandboxDone); err != nil {
				return err
			}
		}
		if _, err := t.ExecContext(ctx, `UPDATE runners SET last_seen_at = ?, online = 1 WHERE id = ?`, now, r.ID); err != nil {
			return err
		}
		if !r.online {
			t.emit(runnerStatus(r.ID, r.Name, r.Owner.ID, true))
		}
		if in.Running == nil {
			return nil
		}
		rows, err := t.QueryContext(ctx, `SELECT id FROM runner_jobs WHERE runner_id = ? AND state = 'running' AND started_at < ?`, r.ID, now-runnerLostGrace.Milliseconds())
		if err != nil {
			return err
		}
		var lost []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			if !slices.Contains(in.Running, id) {
				lost = append(lost, id)
			}
		}
		rows.Close()
		for _, id := range lost {
			if err := t.finishRunnerJob(ctx, id, "failed", nil, nil, "The runner lost this job (it restarted, or never received it)."); err != nil {
				return err
			}
		}
		failedLost = len(lost) > 0
		return nil
	})
	if err == nil {
		if len(in.ModelRates) > 0 && actor.IsAdmin() {
			if _, err := s.upsertAutoModelPrices(ctx, "runner", in.ModelRates); err != nil && ctx.Err() == nil {
				s.log.WarnContext(ctx, "sync runner model rates", "runner", r.ID, "err", err)
			}
		}
		if failedLost {
			s.kickRunners()
		}
	}
	return err
}

func cancelsForSQL(runnerID int64, running []int64, cutoff int64) (string, []any) {
	q := `SELECT id FROM runner_jobs WHERE runner_id = ? AND state = 'running' AND cancel_requested = 1`
	args := []any{runnerID}
	if n := min(len(running), runnerEndedMax); n > 0 {
		q += ` UNION SELECT id FROM runner_jobs WHERE runner_id = ? AND state NOT IN ('queued', 'running') AND finished_at < ? AND id IN (?` + strings.Repeat(", ?", n-1) + `)`
		args = append(args, runnerID, cutoff)
		for _, id := range running[:n] {
			args = append(args, id)
		}
	}
	return q + ` ORDER BY id`, args
}

// cancelsFor lists the jobs a runner is to stop: the running ones a person
// asked to stop, and those of the ones it says it runs that Waypoint ended
// itself (an audit called off, a step stopped). The answer to a log upload
// tells it too, but a job that prints nothing uploads none, and ran on to
// its own time limit in a slot the queue needed (WP-870).
func (s *Service) cancelsFor(ctx context.Context, runnerID int64, running []int64) ([]int64, error) {
	q, args := cancelsForSQL(runnerID, running, s.nowMS()-runnerEndedGrace.Milliseconds())
	rows, err := s.db.R.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []int64{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// jobNeeds is what a job asks of a runner.
type jobNeeds struct {
	kind, label, dir, cli string
	source                string
	feature               string
	patch                 bool
}

// runnerHasFeatures reports whether r.Features satisfies a comma-separated
// feature requirement string from jobNeeds.feature / jobFeatureCol.
func runnerHasFeatures(have []string, need string) bool {
	for f := range strings.SplitSeq(need, ",") {
		if f != "" && !slices.Contains(have, f) {
			return false
		}
	}
	return true
}

func addJobFeature(dst *string, feat string) {
	if feat == "" {
		return
	}
	if *dst == "" {
		*dst = feat
		return
	}
	for f := range strings.SplitSeq(*dst, ",") {
		if f == feat {
			return
		}
	}
	*dst += "," + feat
}

// runnerCanTake: labels match, the directory is allowed, the CLI is there
// (and not known to be signed out).
func runnerCanTake(r *Runner, n jobNeeds) bool {
	if n.kind == JobReview {
		if !slices.Contains(r.Features, FeatureConfine) {
			return false
		}
		if !slices.Contains(reviewCLIs, n.cli) {
			return false
		}
	}
	if n.kind == JobAutopilotStart {
		req := FeatureAutopilotStart
		if n.feature != "" {
			req = n.feature
		}
		if !runnerHasFeatures(r.Features, req) {
			return false
		}
	}
	if n.kind == JobAutopilot && !slices.Contains(r.Features, FeatureAutopilot) {
		return false
	}
	if n.kind == JobAudit && !slices.Contains(r.Features, FeatureAudit) {
		return false
	}
	if n.kind == JobObjective && !slices.Contains(r.Features, FeatureObjective) {
		return false
	}
	if n.kind == JobSandboxDrill && !slices.Contains(r.Features, FeatureSandboxDrill) {
		return false
	}
	if n.feature != "" && !runnerHasFeatures(r.Features, n.feature) {
		return false
	}
	if n.label != "" && !slices.Contains(r.Labels, n.label) {
		return false
	}
	if n.dir != "" && !dirAllowed(n.dir, r.AllowedDirs) {
		return false
	}
	if n.cli == GatewayCLI {
		return slices.Contains(r.Features, FeatureGatewayAudit)
	}
	if n.cli != "" {
		i := slices.IndexFunc(r.CLIs, func(c RunnerCLI) bool { return c.Name == n.cli })
		openLLMsOpencode := n.cli == "opencode" && slices.Contains(strings.Split(n.feature, ","), FeatureOpenLLMs)
		if i < 0 || (!openLLMsOpencode && r.CLIs[i].SignedIn != nil && !*r.CLIs[i].SignedIn) {
			return false
		}
	}
	return true
}

// claimOrder is the queue a runner takes from, in turn: the rounds, bot reviews,
// and audits of urgent pull requests and urgent pre-PR tasks/branches (WP-686,
// WP-2287, WP-2884), then the rounds at the front of a merge line, which
// claimRunnerJob takes by frontRounds, not from this list (WP-1618, WP-ADR149),
// every non-audit kind, non-urgent audits of armed open/draft pull requests
// (WP-2349), then non-urgent audits of unarmed/closed pull requests, then the
// other audits.
// Each lists its jobs oldest first; the parameters are the owner, the runner,
// JobAudit, auditSource, the id to start after and a page size.
const claimUrgent = 0

var claimOrder = []string{
	claimUrgent: `SELECT id, kind, source, label, dir, cli, ` + jobFeatureCol + `, coalesce(project_id, 0) FROM runner_jobs WHERE owner_id = ?1 AND state = 'queued' AND (target_runner_id IS NULL OR target_runner_id = ?2)
		AND ` + urgentJob + ` AND id > ?5 ORDER BY id LIMIT ?6`,
	`SELECT id, kind, source, label, dir, cli, ` + jobFeatureCol + `, coalesce(project_id, 0) FROM runner_jobs WHERE owner_id = ?1 AND state = 'queued' AND (target_runner_id IS NULL OR target_runner_id = ?2)
		AND kind != ?3 AND id > ?5 ORDER BY id LIMIT ?6`,
	`SELECT id, kind, source, label, dir, cli, ` + jobFeatureCol + `, coalesce(project_id, 0) FROM runner_jobs WHERE owner_id = ?1 AND state = 'queued' AND (target_runner_id IS NULL OR target_runner_id = ?2)
		AND ` + armedPRAuditJob + ` AND id > ?5 ORDER BY id LIMIT ?6`,
	`SELECT id, kind, source, label, dir, cli, ` + jobFeatureCol + `, coalesce(project_id, 0) FROM runner_jobs WHERE owner_id = ?1 AND state = 'queued' AND (target_runner_id IS NULL OR target_runner_id = ?2)
		AND kind = ?3 AND source = ?4 AND source_id IN (SELECT id FROM code_audits WHERE pr_id IS NOT NULL) AND NOT ` + armedPRAuditJob + ` AND id > ?5 ORDER BY id LIMIT ?6`,
	`SELECT id, kind, source, label, dir, cli, ` + jobFeatureCol + `, coalesce(project_id, 0) FROM runner_jobs WHERE owner_id = ?1 AND state = 'queued' AND (target_runner_id IS NULL OR target_runner_id = ?2)
		AND kind = ?3 AND NOT (source = ?4 AND source_id IN (SELECT id FROM code_audits WHERE pr_id IS NOT NULL)) AND id > ?5 ORDER BY id LIMIT ?6`,
}

// jobFeatureCol is the runner feature a queued job needs beyond its kind,
// read from its input (checkRunnerInput's jobNeeds.feature): a task
// session's kickoff (WP-1037), large PR review diffs (WP-2862), non-Claude
// T3/tmux message delivery (WP-2361, WP-2866), OpenLLMs routing on opencode
// (WP-2538, WP-2883), and/or an unreported agent/review/audit job. Multiple
// features are comma-separated and checked by runnerHasFeatures.
const jobFeatureCol = `trim(` +
	`CASE WHEN kind = '` + JobSession + `' AND coalesce(json_extract(input, '$.kickoff'), '') != '' THEN '` + FeatureTaskKickoff + `,' ELSE '' END || ` +
	`CASE WHEN kind = '` + JobReview + `' AND coalesce(json_array_length(json_extract(input, '$.review_diff')), 0) > 0 THEN '` + FeatureReviewDiff + `,' ELSE '' END || ` +
	`CASE WHEN kind = '` + JobMessage + `' AND lower(trim(coalesce(json_extract(input, '$.cli'), ''))) NOT IN ('', 'claude') AND coalesce(json_extract(input, '$.t3_thread_id'), '') != '' THEN '` + FeatureT3Message + `,' ` +
	`WHEN kind = '` + JobMessage + `' AND lower(trim(coalesce(json_extract(input, '$.cli'), ''))) NOT IN ('', 'claude') AND coalesce(json_extract(input, '$.tmux_pane'), '') != '' THEN '` + FeatureTmuxMessage + `,' ELSE '' END || ` +
	`CASE WHEN kind IN ('` + JobAgent + `', '` + JobReview + `', '` + JobAudit + `') AND cli = 'opencode' AND lower(coalesce(json_extract(input, '$.model'), '')) LIKE 'openllms/_%' ` +
	`THEN '` + FeatureOpenLLMs + `,' ELSE '' END || ` +
	`CASE WHEN kind IN ('` + JobAgent + `', '` + JobReview + `', '` + JobAudit + `') AND coalesce(json_extract(input, '$.unreported'), 0) != 0 THEN '` + FeatureUnreported + `,' ELSE '' END, ` +
	`',')`

// jobFeatureColJ is jobFeatureCol for queries that name the job j (jobCols),
// so what a job waits for (queuedWhy) agrees with what a runner may claim.
const jobFeatureColJ = `trim(` +
	`CASE WHEN j.kind = '` + JobSession + `' AND coalesce(json_extract(j.input, '$.kickoff'), '') != '' THEN '` + FeatureTaskKickoff + `,' ELSE '' END || ` +
	`CASE WHEN j.kind = '` + JobReview + `' AND coalesce(json_array_length(json_extract(j.input, '$.review_diff')), 0) > 0 THEN '` + FeatureReviewDiff + `,' ELSE '' END || ` +
	`CASE WHEN j.kind = '` + JobMessage + `' AND lower(trim(coalesce(json_extract(j.input, '$.cli'), ''))) NOT IN ('', 'claude') AND coalesce(json_extract(j.input, '$.t3_thread_id'), '') != '' THEN '` + FeatureT3Message + `,' ` +
	`WHEN j.kind = '` + JobMessage + `' AND lower(trim(coalesce(json_extract(j.input, '$.cli'), ''))) NOT IN ('', 'claude') AND coalesce(json_extract(j.input, '$.tmux_pane'), '') != '' THEN '` + FeatureTmuxMessage + `,' ELSE '' END || ` +
	`CASE WHEN j.kind IN ('` + JobAgent + `', '` + JobReview + `', '` + JobAudit + `') AND j.cli = 'opencode' AND lower(coalesce(json_extract(j.input, '$.model'), '')) LIKE 'openllms/_%' ` +
	`THEN '` + FeatureOpenLLMs + `,' ELSE '' END || ` +
	`CASE WHEN j.kind IN ('` + JobAgent + `', '` + JobReview + `', '` + JobAudit + `') AND coalesce(json_extract(j.input, '$.unreported'), 0) != 0 THEN '` + FeatureUnreported + `,' ELSE '' END, ` +
	`',')`

func isBabysitPushJob(source, kind string) bool {
	return (source == babysitSource || source == babysitHeldSource) && kind != JobAudit
}

// babysitJobLiveSessionQ reports whether queued job jobID is a non-audit
// babysit round or held-edit push job whose PR currently has an active live
// agent session working on its branch, linked task, or PR claim (WP-2458).
func (s *Service) babysitJobLiveSessionQ(ctx context.Context, q kernel.Queryer, jobID int64) (prID int64, deferring bool) {
	prID, deferring, _ = s.babysitJobLiveSession(ctx, q, jobID)
	return prID, deferring
}

// claimDeferredByLiveSession is babysitJobLiveSessionQ for a claim pass: it
// also counts the deferral, once per episode rather than once per runner poll
// (the babysit's wait says whether an earlier poll's nudge already recorded it).
func (s *Service) claimDeferredByLiveSession(ctx context.Context, q kernel.Queryer, jobID int64) (prID int64, deferring bool) {
	prID, deferring, fresh := s.babysitJobLiveSession(ctx, q, jobID)
	if deferring && fresh {
		babysitLiveSessionDeferrals.WithLabelValues("claim").Inc()
	}
	return prID, deferring
}

// babysitJobLiveSession is babysitJobLiveSessionQ, and says whether the
// deferral is new: the babysit isn't already waiting on a live session.
func (s *Service) babysitJobLiveSession(ctx context.Context, q kernel.Queryer, jobID int64) (prID int64, deferring, fresh bool) {
	var kind, source string
	var sourceID int64
	if err := q.QueryRowContext(ctx, `SELECT kind, source, source_id FROM runner_jobs WHERE id = ?`, jobID).Scan(&kind, &source, &sourceID); err != nil {
		return 0, false, false
	}
	if !isBabysitPushJob(source, kind) || sourceID == 0 {
		return 0, false, false
	}
	b, err := scanBabysit(q.QueryRowContext(ctx, `SELECT `+babysitCols+babysitFrom+` WHERE b.id = ? AND b.ended_at IS NULL`, sourceID))
	if err != nil || b == nil {
		return 0, false, false
	}
	pr, err := s.prByID(ctx, q, b.PRID)
	if err != nil || pr == nil {
		return 0, false, false
	}
	// This copy of the babysit is thrown away, so the once-per-release cap
	// metric and log can't be remembered on it: leave them to the babysit's
	// own step, or each poll of a capped, still-queued job would repeat them.
	b.liveCapReleased = true
	if _, ok := s.liveSessionOnPRQ(ctx, q, b, pr); !ok {
		return 0, false, false
	}
	return pr.ID, true, !isLiveSessionWait(b.Wait)
}

// claimable lists up to ten queued jobs of one claimOrder query that the
// runner may take, leaving out reviewer audits that defer to a sibling's
// panel (deferrals), quota-held automated Claude jobs (qHold), and
// babysit/held push jobs whose PR has an active live session. It looks through
// the queue a page at a time: older jobs this runner can't take must not hide
// the ones it can. Any deferred PR IDs are returned so claimRunnerJob can nudge
// them after selection without mutating state here.
func (s *Service) claimable(ctx context.Context, r *Runner, q string, lanes []string, deferrals *panelDeferrals, qHold *claudeQuotaCache, openLLMsRunners []*Runner) (ids []int64, deferredPRs []int64, err error) {
	const page = 100
	gwState, err := s.gatewaySlotState(ctx)
	if err != nil {
		return nil, nil, err
	}
	gatewayFull, prepFull := gwState.gatewayFull(), gwState.prepFull()
	for after := int64(0); len(ids) < 10; {
		rows, err := s.db.R.QueryContext(ctx, q, r.Owner.ID, r.ID, JobAudit, auditSource, after, page)
		if err != nil {
			return nil, nil, err
		}
		type cand struct {
			id        int64
			needs     jobNeeds
			projectID int64
			isAudit   bool
			isBabysit bool
		}
		var pageCands []cand
		seen := 0
		for rows.Next() {
			var id, projectID int64
			var n jobNeeds
			if err := rows.Scan(&id, &n.kind, &n.source, &n.label, &n.dir, &n.cli, &n.feature, &projectID); err != nil {
				rows.Close()
				return nil, nil, err
			}
			seen, after = seen+1, id
			if n.cli == GatewayCLI && (gatewayFull || (prepFull && n.source == prepAgentSource)) {
				continue
			}
			if _, ok := claimLane(r, n, lanes); ok && runnerCanTake(r, n) {
				pageCands = append(pageCands, cand{
					id: id, needs: n, projectID: projectID,
					isAudit:   n.kind == JobAudit && n.source == auditSource,
					isBabysit: isBabysitPushJob(n.source, n.kind),
				})
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, nil, err
		}
		for _, c := range pageCands {
			if held, err := qHold.held(ctx, c.needs.kind, c.needs.source, c.needs.cli, c.projectID); err == nil && held {
				continue
			}
			if c.isAudit && deferrals.defers(ctx, c.id) {
				continue
			}
			if c.isAudit && s.auditHelperDefersToOpenLLMsRunner(ctx, s.db.R, qHold, r, c.id, c.projectID, c.needs, openLLMsRunners) {
				continue
			}
			if c.isAudit {
				if _, def := s.auditHelperDeferredByInFlightQ(ctx, s.db.R, qHold, r, c.id, c.projectID, c.needs.cli); def {
					continue
				}
			}
			if c.isBabysit {
				if prID, deferring := s.claimDeferredByLiveSession(ctx, s.db.R, c.id); deferring {
					if !slices.Contains(deferredPRs, prID) {
						deferredPRs = append(deferredPRs, prID)
					}
					continue
				}
				if prID, deferring := s.babysitJobOverlapApplyQ(ctx, s.db.R, c.id); deferring {
					if prID != 0 && !slices.Contains(deferredPRs, prID) {
						deferredPRs = append(deferredPRs, prID)
					}
					continue
				}
			}
			if c.needs.source == prReconcileSource {
				if _, deferring := s.reconcileJobLiveSessionQ(ctx, s.db.R, c.id); deferring {
					continue
				}
				if _, deferring := s.reconcileJobBabysitPushQ(ctx, s.db.R, c.id); deferring {
					continue
				}
			}
			ids = append(ids, c.id)
			if len(ids) == 10 {
				break
			}
		}
		if seen < page {
			break
		}
	}
	return ids, deferredPRs, nil
}

// frontRound is a queued round of a babysit whose pull request is at the
// front of its merge line, with what a runner needs to know to take it.
type frontRound struct {
	id        int64
	needs     jobNeeds
	target    sql.NullInt64
	projectID int64
}

// queuedFrontRounds lists the owner's queued rounds of the pull requests at
// the front of their merge lines (lineFrontPR), in the order runners take
// them: the line whose babysit rounds least recently got a runner first
// (never: first), so two repos' fronts alternate, then the oldest job. At
// most one pull request per line is the front, so the list is short. Both
// claiming and jobsAhead read it, so they agree (WP-1618, WP-ADR149).
func (s *Service) queuedFrontRounds(ctx context.Context, owner int64) ([]frontRound, error) {
	// #nosec G202 -- fixed SQL fragments; values are bound
	rows, err := s.db.R.QueryContext(ctx, `SELECT j.id, j.kind, j.source, j.label, j.dir, j.cli, `+jobFeatureColJ+`, j.target_runner_id, coalesce(j.project_id, 0)
		FROM runner_jobs j JOIN babysits b ON b.id = j.source_id JOIN pull_requests p ON p.id = b.pr_id
		WHERE j.owner_id = ? AND j.state = 'queued' AND j.source = ? AND j.kind != ? AND b.ended_at IS NULL AND `+lineFrontPR+`
		  AND NOT EXISTS (
		      SELECT 1 FROM pr_overlaps o
		      JOIN runner_jobs oj ON oj.id = o.runner_job_id
		      WHERE o.status = 'applying' AND o.stage = 'apply'
		        AND oj.state = 'queued' AND oj.id < j.id
		        AND `+overlapStage2GatedPRSQL("p.id")+`
		  )
		ORDER BY coalesce((SELECT max(j2.started_at) FROM runner_jobs j2 JOIN babysits b2 ON b2.id = j2.source_id JOIN pull_requests p2 ON p2.id = b2.pr_id
			WHERE j2.source = ? AND p2.forge_id = p.forge_id AND lower(p2.repo) = lower(p.repo) AND p2.base_ref = p.base_ref), 0), j.id`,
		owner, babysitSource, JobAudit, babysitSource)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []frontRound
	for rows.Next() {
		var f frontRound
		n := &f.needs
		if err := rows.Scan(&f.id, &n.kind, &n.source, &n.label, &n.dir, &n.cli, &n.feature, &f.target, &f.projectID); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// frontRounds lists up to ten queued rounds at the front of a merge line
// that the runner may take, in queuedFrontRounds's order: those not kept
// for another runner, of a lane the poll asks for, that the runner has the
// CLI for. A round is never a gateway job (EnqueueRunnerJob), so
// claimable's limit on those has nothing to hold here. Any PRs deferred due to
// an active live session are returned in deferredPRs so claimRunnerJob can
// nudge them after selection.
func (s *Service) frontRounds(ctx context.Context, r *Runner, lanes []string) (ids []int64, deferredPRs []int64, err error) {
	return s.frontRoundsWithQuota(ctx, r, lanes, s.newClaudeQuotaCache(s.db.R, r.Owner.ID))
}

func (s *Service) frontRoundsWithQuota(ctx context.Context, r *Runner, lanes []string, qHold *claudeQuotaCache) (ids []int64, deferredPRs []int64, err error) {
	all, err := s.queuedFrontRounds(ctx, r.Owner.ID)
	if err != nil {
		return nil, nil, err
	}
	for _, f := range all {
		if f.target.Valid && f.target.Int64 != r.ID {
			continue
		}
		if held, err := qHold.held(ctx, f.needs.kind, f.needs.source, f.needs.cli, f.projectID); err == nil && held {
			continue
		}
		if _, ok := claimLane(r, f.needs, lanes); ok && runnerCanTake(r, f.needs) {
			if isBabysitPushJob(f.needs.source, f.needs.kind) {
				if prID, deferring := s.claimDeferredByLiveSession(ctx, s.db.R, f.id); deferring {
					if !slices.Contains(deferredPRs, prID) {
						deferredPRs = append(deferredPRs, prID)
					}
					continue
				}
				if prID, deferring := s.babysitJobOverlapApplyQ(ctx, s.db.R, f.id); deferring {
					if prID != 0 && !slices.Contains(deferredPRs, prID) {
						deferredPRs = append(deferredPRs, prID)
					}
					continue
				}
			}
			ids = append(ids, f.id)
			if len(ids) == 10 {
				break
			}
		}
	}
	return ids, deferredPRs, nil
}

// claimRunnerJob takes the oldest queued job of the runner's owner that
// this runner may run, atomically. Rounds, bot reviews (WP-2884), and audits
// of urgent pull requests (and audits of urgent pre-PR tasks/branches, WP-2287,
// and Stage-2 overlap applies on urgent pull requests' branches) go first,
// then the round of a pull request at the front of its merge
// line, the line served least recently first (frontRounds): a round of a
// pull request further back must not hold up the one the line waits for
// (WP-1618, WP-ADR149). Non-urgent audits come after every other kind, with
// audits of armed open/draft pull requests ahead of unarmed pull request
// audits (WP-2349), and pull request audits ahead of other audits: those are
// background reads, and a batch of them queued at once would otherwise hold
// the runner for hours while babysit rounds, autopilot steps, sessions and the
// audit an armed pull request waits for queue behind them (WP-356). Only jobs
// poll's lanes, when it names some (WP-366). A round audit's job gets the
// round's finished panel runs set in its input as it is claimed
// (withPriorPanel), one read of the round's helper runs per such claim.
func (s *Service) claimRunnerJob(ctx context.Context, actor *Actor, r *Runner, lanes []string) (*RunnerClaim, error) {
	var nudgePRs []int64
	addNudge := func(prID int64) {
		if prID != 0 && !slices.Contains(nudgePRs, prID) {
			nudgePRs = append(nudgePRs, prID)
		}
	}
	defer func() {
		for _, prID := range nudgePRs {
			s.nudgeBabysitIfIdle(prID)
		}
	}()
	// Retry once if every candidate in a higher tier was freshly deferred
	// inside the write tx (e.g. a concurrent runner claimed the panel-owning
	// sibling between claimable() and s.write()), so this runner can fall
	// through to claimable lower-tier work in the same poll (WP-2398).
	for attempt := range 2 {
		var ids []int64
		var err error
		deferrals := s.panelDeferralsQ(s.db.R)
		qHold := s.newClaudeQuotaCache(s.db.R, r.Owner.ID)
		openLLMsRunners := s.openLLMsHelperRunnersFor(ctx, qHold, r)
		for i, q := range claimOrder {
			if i == claimUrgent+1 {
				var defPRs []int64
				ids, defPRs, err = s.frontRoundsWithQuota(ctx, r, lanes, qHold)
				for _, prID := range defPRs {
					addNudge(prID)
				}
				if err != nil || len(ids) > 0 {
					break
				}
			}
			var defPRs []int64
			ids, defPRs, err = s.claimable(ctx, r, q, lanes, deferrals, qHold, openLLMsRunners)
			for _, prID := range defPRs {
				addNudge(prID)
			}
			if err != nil || len(ids) > 0 {
				break
			}
		}
		if err != nil || len(ids) == 0 {
			return nil, err
		}
		s.settleCandidateAuditSiblings(ctx, ids)
		if hook := s.runners.claimBeforeWrite; hook != nil {
			hook(attempt)
		}
		signer := s.sandboxSigner(ctx, r)
		var claim *RunnerClaim
		var claimIsAudit bool
		var claimAuditID int64
		var claimProjectID int64
		var claimStrippedPanel bool
		var claimOmittedHelpers bool
		deferred := false
		var txNudgePRs []int64
		err = s.write(ctx, actor, func(t *tx) error {
			deferred = false
			txNudgePRs = nil
			claimIsAudit = false
			claimAuditID = 0
			claimProjectID = 0
			claimStrippedPanel = false
			claimOmittedHelpers = false
			inTxHold := s.newClaudeQuotaCache(t, r.Owner.ID)
			var inTxOpenLLMsLoaded bool
			var inTxOpenLLMs []*Runner
			getInTxOpenLLMs := func() []*Runner {
				if !inTxOpenLLMsLoaded {
					inTxOpenLLMs = s.openLLMsHelperRunnersForCachedQ(ctx, t, inTxHold, r)
					inTxOpenLLMsLoaded = true
				}
				return inTxOpenLLMs
			}
			for _, id := range ids {
				if hold, err := s.jobQuotaHoldInfoQ(ctx, t, inTxHold, id); err == nil && hold != nil {
					deferred = true
					metricKind := hold.Kind
					if hold.InFlight {
						metricKind = "in_flight"
					}
					claudeQuotaHoldActionsTotal.WithLabelValues("claim_defer", cmp(metricKind, "limit")).Inc()
					s.log.InfoContext(ctx, "deferring automated Claude runner job for Claude quota",
						"job", id, "owner", r.Owner.ID, "kind", hold.Kind, "in_flight", hold.InFlight, "in_flight_count", hold.InFlightCount, "reason", hold.Reason)
					continue
				}
				if s.jobPanelDeferredQ(ctx, t, id) {
					deferred = true
					s.log.InfoContext(ctx, "deferring sibling audit claim while sibling panel runs", "job", id)
					continue
				}
				if s.auditHelperDefersToOpenLLMsRunnerByID(ctx, t, inTxHold, r, id, getInTxOpenLLMs) {
					deferred = true
					s.log.InfoContext(ctx, "deferring audit claim to online OpenLLMs helper runner", "job", id, "runner", r.ID)
					continue
				}
				if hold, def := s.auditHelperDeferredByInFlightByID(ctx, t, inTxHold, r, id); def {
					deferred = true
					claudeQuotaHoldActionsTotal.WithLabelValues("helper_in_flight_defer", "in_flight").Inc()
					s.log.InfoContext(ctx, "deferring non-Claude audit with Claude helpers while Claude job is in flight",
						"job", id, "owner", r.Owner.ID, "runner", r.ID, "in_flight_count", hold.InFlightCount, "reason", hold.Reason)
					continue
				}
				if prID, deferring := s.claimDeferredByLiveSession(ctx, t, id); deferring {
					deferred = true
					if !slices.Contains(txNudgePRs, prID) {
						txNudgePRs = append(txNudgePRs, prID)
					}
					s.log.InfoContext(ctx, "deferring queued babysit round while live session is active on PR", "job", id, "pr", prID)
					continue
				}
				if prID, deferring := s.babysitJobOverlapApplyQ(ctx, t, id); deferring {
					deferred = true
					if prID != 0 && !slices.Contains(txNudgePRs, prID) {
						txNudgePRs = append(txNudgePRs, prID)
					}
					s.log.InfoContext(ctx, "deferring queued babysit push while Stage-2 PR overlap apply is active on PR", "job", id, "pr", prID)
					continue
				}
				if prID, deferring := s.reconcileJobLiveSessionQ(ctx, t, id); deferring {
					deferred = true
					s.log.InfoContext(ctx, "deferring queued PR overlap reconciliation push while live session is active on PR", "job", id, "pr", prID)
					continue
				}
				if prID, deferring := s.reconcileJobBabysitPushQ(ctx, t, id); deferring {
					deferred = true
					s.log.InfoContext(ctx, "deferring queued Stage-2 PR overlap apply while babysit push is running on PR", "job", id, "pr", prID)
					continue
				}
				var c RunnerClaim
				var input string
				var source, cli string
				var sid int64
				var project sql.NullInt64
				err := t.QueryRowContext(ctx, `UPDATE runner_jobs SET state = 'running', runner_id = ?, runner_name = ?, started_at = ?, attempts = attempts + 1
					WHERE id = ? AND state = 'queued' RETURNING id, kind, title, input, timeout, source, source_id, project_id, cli`, r.ID, r.Name, s.nowMS(), id).Scan(&c.ID, &c.Kind, &c.Title, &input, &c.Timeout, &source, &sid, &project, &cli)
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				if err != nil {
					return err
				}
				if input, cli, err = s.escalateClaim(ctx, t, r, &claimedJob{id: c.ID, kind: c.Kind, cli: cli, input: input, source: source, sourceID: sid}); err != nil {
					return err
				}
				c.Input = json.RawMessage(input)
				if c.Kind == JobAudit && source == auditSource {
					claimIsAudit = true
					claimAuditID = sid
					claimProjectID = project.Int64
					if sid != 0 {
						updated, strippedPanel := s.stripPanelIfHeldElsewhereQ(ctx, t, c.Input, sid)
						if strippedPanel {
							claimStrippedPanel = true
							// The input is the record of who holds the round's
							// panel (roundPanelAuditsQ): this job ran without it.
							if _, err := t.ExecContext(ctx, `UPDATE runner_jobs SET input = ? WHERE id = ?`, string(updated), c.ID); err != nil {
								return err
							}
							c.Input = updated
						}
					}
					if updated, omitKind, omitted := s.omitQuotaHeldClaudeHelpersQ(ctx, t, inTxHold, r.Owner.ID, claimProjectID, r, c.Input); omitted {
						claimOmittedHelpers = true
						claudeQuotaHoldActionsTotal.WithLabelValues("helper_omit_claim", cmp(omitKind, "limit")).Inc()
						s.log.InfoContext(ctx, "omitting Claude audit helpers at claim: Claude quota held or exhausted and runner lacks OpenLLMs helpers",
							"job", c.ID, "audit", sid, "owner", r.Owner.ID, "project", claimProjectID, "kind", omitKind)
						// Persist the truthful helper omission so ranWithoutPanel
						// does not assume this job ran the panel under a Claude hold.
						if _, err := t.ExecContext(ctx, `UPDATE runner_jobs SET input = ? WHERE id = ?`, string(updated), c.ID); err != nil {
							return err
						}
						c.Input = updated
					} else if updated, changed, divertReason := s.applyAuditHelpersForRunnerCachedQ(ctx, t, inTxHold, r.Owner.ID, claimProjectID, c.ID, r, c.Input); changed {
						// Persist rewritten helper CLI only when helpers actually
						// diverted off Claude so in-flight Claude-helper accounting
						// and quota_guard stay accurate without extra DB writes on
						// healthy FallbackCLI-only adjustments.
						if divertReason != "" {
							if _, err := t.ExecContext(ctx, `UPDATE runner_jobs SET input = ? WHERE id = ?`, string(updated), c.ID); err != nil {
								return err
							}
							claudeQuotaHoldActionsTotal.WithLabelValues("helper_reroute", divertReason).Inc()
							s.log.InfoContext(ctx, "rerouted audit helpers off Claude at claim",
								"job", c.ID, "audit", sid, "owner", r.Owner.ID, "project", claimProjectID, "reason", divertReason)
						}
						c.Input = updated
					}
				}
				if !slices.Contains(r.Features, FeatureWorkClock) {
					var in struct {
						WorkTimeout int `json:"work_timeout"`
					}
					if json.Unmarshal(c.Input, &in) == nil && in.WorkTimeout > 0 && in.WorkTimeout < c.Timeout {
						c.Timeout = in.WorkTimeout
					}
				}
				if source == prReconcileSource {
					if err := recordOverlapApplyHeads(ctx, t, c.ID); err != nil {
						return err
					}
				}
				if err := s.recordHandedOver(ctx, t, c.Kind, c.Input, source, c.Timeout, r.Owner.ID); err != nil {
					return err
				}
				c.Lane, _ = claimLane(r, jobNeeds{kind: c.Kind, source: source, cli: cli}, lanes)
				if agent, ok := jobTokenAgent(c.Kind, c.Input); ok {
					ro, perms := jobTokenPermissionsFor(c.Kind, source, c.Input)
					if c.Token, err = t.mintJobToken(ctx, c.ID, r.Owner.ID, agent, c.Timeout, ro, perms); err != nil {
						return err
					}
					if signer != nil && project.Valid {
						if c.Sandbox, err = signer.sign(ctx, t, s.now(), &c, project.Int64); err != nil {
							s.log.WarnContext(ctx, "sandbox spec", "job", c.ID, "err", err)
							c.Sandbox = nil
						}
					}
				}
				if launchesSession(c.Kind) {
					var prefs string
					if err := t.QueryRowContext(ctx, `SELECT prefs FROM users WHERE id = ?`, r.Owner.ID).Scan(&prefs); err != nil {
						return err
					}
					var p UserPrefs
					if err := json.Unmarshal([]byte(prefs), &p); err != nil {
						s.log.WarnContext(ctx, "session settings unreadable; the session starts without them", "job", c.ID, "user", r.Owner.ID, "err", err)
					} else if p.Sessions != nil && (!p.Sessions.All.Empty() || len(p.Sessions.Repos) > 0) {
						c.Launch = p.Sessions
					}
				}
				if c.Kind == JobSandboxDrill && source == sandboxDrillSource {
					c.Sessions = s.drillSessions(ctx, t, signer, r, &c, sid)
				}
				claim = &c
				t.emit(jobUpdated(&c, "running", r.ID, r.Owner.ID, 0))
				return nil
			}
			return nil
		})
		for _, prID := range txNudgePRs {
			addNudge(prID)
		}
		if err == nil && claim != nil && claimIsAudit {
			updated := claim.Input
			if !claimStrippedPanel && !claimOmittedHelpers {
				updated = s.attachPriorPanel(ctx, updated, claimAuditID)
			}
			if !slices.Contains(r.Features, FeatureTieredHelpers) {
				updated = stripTieredJudgeChecks(updated)
			}
			claim.Input = updated
		}
		if err != nil || claim != nil || !deferred || attempt == 1 {
			return claim, err
		}
	}
	return nil, nil
}

// settleCandidateAuditSiblings settles any finished sibling audits for queued
// candidate audit jobs before claimRunnerJob enters its single-writer tx.
func (s *Service) settleCandidateAuditSiblings(ctx context.Context, ids []int64) {
	for _, id := range ids {
		var kind, source string
		var sid int64
		if s.db.R.QueryRowContext(ctx, `SELECT kind, source, source_id FROM runner_jobs WHERE id = ?`, id).Scan(&kind, &source, &sid) == nil &&
			kind == JobAudit && source == auditSource && sid != 0 {
			s.settleRoundSiblings(ctx, sid)
		}
	}
}

// withPriorPanel returns an audit job's input with prior panel runs attached
// (or stripped when the round's Claude reviewer holds the panel,
// roundPanelHeldElsewhereQ). Used by tests; claimRunnerJob runs
// stripPanelIfHeldElsewhereQ inside s.write and attachPriorPanel on s.db.R
// after committing (WP-2874).
func (s *Service) withPriorPanel(ctx context.Context, input json.RawMessage, auditID int64) json.RawMessage {
	s.settleRoundSiblings(ctx, auditID)
	out, stripped := s.stripPanelIfHeldElsewhereQ(ctx, s.db.R, input, auditID)
	if stripped {
		return out
	}
	return s.attachPriorPanel(ctx, out, auditID)
}

// stripPanelIfHeldElsewhereQ strips helpers.panel and helpers.prior when
// auditID is the round's own audit (review-round:N or :other), the round has
// no reusable prior panel runs yet, and the round's Claude reviewer (:sonnet)
// currently has a queued job with a panel (WP-2123). Running only this
// minimal indexed check inside claimRunnerJob's single-writer transaction
// avoids reading/decoding priorPanel helper runs while holding the SQLite
// writer lock (WP-2874).
func (s *Service) stripPanelIfHeldElsewhereQ(ctx context.Context, q queryer, input json.RawMessage, auditID int64) (json.RawMessage, bool) {
	var in map[string]json.RawMessage
	if json.Unmarshal(input, &in) != nil {
		return input, false
	}
	var h map[string]json.RawMessage
	if json.Unmarshal(in["helpers"], &h) != nil || h == nil {
		return input, false
	}
	var panel []json.RawMessage
	if json.Unmarshal(h["panel"], &panel) != nil || len(panel) == 0 {
		return input, false
	}
	var key string
	if err := q.QueryRowContext(ctx, `SELECT coalesce(request_key, '') FROM code_audits WHERE id = ?`, auditID).Scan(&key); err != nil {
		return input, false
	}
	round := roundOfKey(key)
	if round == 0 {
		return input, false
	}
	k1, _, k3 := roundAuditKeys(round)
	if key != k1 && key != k3 {
		return input, false
	}
	if s.hasRoundPanelRunsQ(ctx, q, round) {
		return input, false
	}
	held, err := s.roundPanelHeldElsewhereQ(ctx, q, auditID)
	if err != nil {
		s.log.WarnContext(ctx, "read whether another audit of the round holds the panel", "audit", auditID, "err", err)
		return input, false
	}
	if !held {
		return input, false
	}
	delete(h, "panel")
	delete(h, "prior")
	hb, err := json.Marshal(h)
	if err != nil {
		return input, false
	}
	in["helpers"] = hb
	out, err := json.Marshal(in)
	if err != nil {
		return input, false
	}
	s.log.InfoContext(ctx, "the round's reviewer holds the panel; skipping duplicate panel at claim", "audit", auditID)
	return out, true
}

// attachPriorPanel reads the round's reusable finished panel runs on the read
// pool (outside s.write) and attaches them to helpers.prior in input, or drops
// a stale helpers.prior when none exist (WP-2874).
func (s *Service) attachPriorPanel(ctx context.Context, input json.RawMessage, auditID int64) json.RawMessage {
	var in map[string]json.RawMessage
	if json.Unmarshal(input, &in) != nil {
		return input
	}
	var h map[string]json.RawMessage
	if json.Unmarshal(in["helpers"], &h) != nil || h == nil {
		return input
	}
	var panel []json.RawMessage
	if json.Unmarshal(h["panel"], &panel) != nil || len(panel) == 0 {
		return input
	}
	var prior []AuditHelperRun
	if auditID != 0 {
		prior = s.priorPanel(ctx, auditID)
	}
	if len(prior) == 0 {
		if _, stale := h["prior"]; !stale {
			return input
		}
		delete(h, "prior")
	} else {
		pb, err := json.Marshal(prior)
		if err != nil {
			return input
		}
		h["prior"] = pb
		s.log.InfoContext(ctx, "prior panel runs attached at claim", "audit", auditID, "runs", len(prior))
	}
	hb, err := json.Marshal(h)
	if err != nil {
		return input
	}
	in["helpers"] = hb
	out, err := json.Marshal(in)
	if err != nil {
		return input
	}
	return out
}

// stripTieredJudgeChecks removes two_stage/propose_judge panel checks from the
// claimed audit job input when the claiming runner does not advertise
// FeatureTieredHelpers, preventing an older runner from emitting unjudged
// proposer candidates as confirmed findings (WP-2068).
func stripTieredJudgeChecks(input json.RawMessage) json.RawMessage {
	var in map[string]json.RawMessage
	if json.Unmarshal(input, &in) != nil {
		return input
	}
	var h map[string]json.RawMessage
	if json.Unmarshal(in["helpers"], &h) != nil || h == nil {
		return input
	}
	var panel []PanelCheck
	if json.Unmarshal(h["panel"], &panel) != nil || len(panel) == 0 {
		return input
	}
	kept := make([]PanelCheck, 0, len(panel))
	dropped := false
	for _, pc := range panel {
		if strings.TrimSpace(pc.JudgePrompt) != "" {
			dropped = true
			continue
		}
		kept = append(kept, pc)
	}
	if !dropped {
		return input
	}
	pb, err := json.Marshal(kept)
	if err != nil {
		return input
	}
	h["panel"] = pb
	hb, err := json.Marshal(h)
	if err != nil {
		return input
	}
	in["helpers"] = hb
	out, err := json.Marshal(in)
	if err != nil {
		return input
	}
	return out
}

func jobUpdated(c *RunnerClaim, state string, runner, owner, size int64) *Event {
	return &Event{Kind: EvRunnerJobUpdated, UserID: owner, Data: map[string]any{"job": c.ID, "kind": c.Kind, "state": state, "runner": runner, "size": size}}
}

// jobUntakenError is the error of a queued job that expired with no runner
// having taken it.
const jobUntakenError = "No runner took this job within a day."

// CheckRunners (every 30 s from the scheduler) announces runners that went
// quiet, expires jobs nobody finished or took, and forgets old finished ones.
func (s *Service) CheckRunners(ctx context.Context) {
	now := s.nowMS()
	var wentOffline []*Runner
	var expiredRunning, unpinned bool
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		rows, err := t.QueryContext(ctx, `SELECT id, name, owner_id FROM runners WHERE online = 1 AND (last_seen_at IS NULL OR last_seen_at < ?)`, now-runnerOnlineFor.Milliseconds())
		if err != nil {
			return err
		}
		var gone []*Runner
		for rows.Next() {
			var r Runner
			if err := rows.Scan(&r.ID, &r.Name, &r.Owner.ID); err != nil {
				rows.Close()
				return err
			}
			gone = append(gone, &r)
		}
		rows.Close()
		for _, r := range gone {
			if _, err := t.ExecContext(ctx, `UPDATE runners SET online = 0 WHERE id = ?`, r.ID); err != nil {
				return err
			}
			if res, err := t.ExecContext(ctx, `UPDATE runner_jobs SET target_runner_id = NULL WHERE state = 'queued' AND kind = ? AND source = ? AND target_runner_id = ?`,
				JobAudit, auditSource, r.ID); err != nil {
				return err
			} else if n, _ := res.RowsAffected(); n > 0 {
				unpinned = true
			}
			t.emit(runnerStatus(r.ID, r.Name, r.Owner.ID, false))
		}
		wentOffline = gone
		// Queued Claude jobs are read whatever their age, to note the ones
		// quota holds (sweepQueued).
		rows, err = t.QueryContext(ctx, `SELECT id, state, owner_id, kind, source, source_id, cli, coalesce(project_id, 0), created_at, coalesce(quota_held_at, 0)
			FROM runner_jobs WHERE (state = 'running' AND started_at + (timeout + ?) * 1000 < ?) OR (state = 'queued' AND (created_at < ? OR lower(cli) = 'claude'))`,
			int(runnerExpireAfter.Seconds()), now, now-runnerQueuedFor.Milliseconds())
		if err != nil {
			return err
		}
		var old []sweptJob
		for rows.Next() {
			var o sweptJob
			if err := rows.Scan(&o.id, &o.state, &o.ownerID, &o.kind, &o.source, &o.sourceID, &o.cli, &o.projectID, &o.createdAt, &o.quotaHeldAt); err != nil {
				rows.Close()
				return err
			}
			old = append(old, o)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		quotaCaches := map[int64]*claudeQuotaCache{}
		for _, o := range old {
			msg := "The runner didn't report back before the job's timeout (plus 5 minutes)."
			if o.state == "queued" {
				c := quotaCaches[o.ownerID]
				if c == nil {
					c = s.newClaudeQuotaCache(t, o.ownerID)
					quotaCaches[o.ownerID] = c
				}
				var err error
				if msg, err = t.sweepQueued(ctx, c, o, now); err != nil {
					return err
				}
				if msg == "" {
					continue
				}
			} else {
				expiredRunning = true
			}
			if err := t.finishRunnerJob(ctx, o.id, "expired", nil, nil, msg); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		s.log.WarnContext(ctx, "check runners", "err", err)
	} else {
		wake := expiredRunning || unpinned
		for _, r := range wentOffline {
			s.clearCapacity(r.ID)
			if s.releaseDrainLease(r.Owner.ID, r.ID) {
				wake = true
			}
		}
		if wake {
			s.kickRunners()
		}
	}
	s.runners.mu.Lock()
	prune := s.now().Sub(s.runners.pruned) > time.Hour
	if prune {
		s.runners.pruned = s.now()
	}
	s.runners.mu.Unlock()
	if prune {
		cut := now - runnerKeepJobs.Milliseconds()
		// Delete the expired jobs' log chunks first, in bounded writes: a
		// job streams one chunk per append, so letting the job delete
		// cascade would size each write by how chatty 200 jobs were.
		const chunkBatch = 1000
		for ctx.Err() == nil {
			res, err := s.db.W.ExecContext(ctx, `DELETE FROM runner_job_log_chunks WHERE rowid IN (
				SELECT c.rowid FROM runner_jobs j JOIN runner_job_log_chunks c ON c.job_id = j.id
				WHERE j.state NOT IN ('queued','running') AND j.finished_at IS NOT NULL AND j.finished_at < ?
				LIMIT ?
			)`, cut, chunkBatch)
			if err != nil {
				s.log.WarnContext(ctx, "prune runner job logs", "err", err)
				break
			}
			if n, _ := res.RowsAffected(); n < chunkBatch {
				break
			}
		}
		const batch = 200
		for ctx.Err() == nil {
			res, err := s.db.W.ExecContext(ctx, `DELETE FROM runner_jobs WHERE id IN (
				SELECT id FROM runner_jobs
				WHERE state NOT IN ('queued','running') AND finished_at IS NOT NULL AND finished_at < ?
				LIMIT ?
			)`, cut, batch)
			if err != nil {
				s.log.WarnContext(ctx, "prune runner jobs", "err", err)
				break
			}
			n, _ := res.RowsAffected()
			if n < batch {
				break
			}
		}
	}
}
