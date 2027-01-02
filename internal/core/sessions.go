package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"git.jmann.me/claude/waypoint/internal/core/alignment"
	"git.jmann.me/claude/waypoint/internal/core/modelwatch"
	"git.jmann.me/claude/waypoint/internal/core/strength"
	"git.jmann.me/claude/waypoint/internal/harness"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// Session states. The stored state is what the last hook said; reading it
// applies the idle and ended rules.
const (
	SessionWorking = "working"
	SessionWaiting = "waiting"
	SessionIdle    = "idle"
	SessionEnded   = "ended"

	sessionIdleAfter  = 30 * time.Minute
	sessionEndedAfter = 24 * time.Hour
)

// SessionStates are the states a session list can be filtered by.
var SessionStates = []string{SessionWorking, SessionWaiting, SessionIdle, SessionEnded}

// seenSets are the assignments that say a session was heard from at at, for
// every UPDATE that moves last_seen_at. A session that had ended by then, by
// SessionEnd or by 24 hours of silence (sessionState), loses its verified
// human prompts in the same statement: once last_seen_at moves, nothing later
// can tell it had lapsed, and a delegated-task wakeup would bring back a
// prompt from the session that ended (WP-2536, audit 5223.2). The CASEs read
// the row as it was before the update.
func seenSets(at int64) ([]string, []any) {
	const lapsed = `state = 'ended' OR ended_at IS NOT NULL OR ? - last_seen_at >= ?`
	ms := sessionEndedAfter.Milliseconds()
	return []string{
		"last_seen_at = max(last_seen_at, ?)",
		"active_human_prompt_id = CASE WHEN " + lapsed + " THEN NULL ELSE active_human_prompt_id END",
		"delegation_human_prompt_id = CASE WHEN " + lapsed + " THEN NULL ELSE delegation_human_prompt_id END",
	}, []any{at, at, ms, at, ms}
}

// sessionState is the state people read: a session not heard from in 30
// minutes reads as idle, in 24 hours as ended.
func sessionState(stored string, lastSeenMS, nowMS int64) string {
	switch {
	case stored == SessionEnded || nowMS-lastSeenMS >= sessionEndedAfter.Milliseconds():
		return SessionEnded
	case nowMS-lastSeenMS >= sessionIdleAfter.Milliseconds():
		return SessionIdle
	}
	return stored
}

// AgentSession is one agent session as people read it.
type AgentSession struct {
	ID           int64           `json:"id"`
	CLIID        string          `json:"cli_id"`
	CLI          string          `json:"cli"`
	Machine      string          `json:"machine"`
	User         *UserRef        `json:"user"`
	Agent        string          `json:"agent"`
	Model        string          `json:"model,omitempty"`
	Cwd          string          `json:"cwd"`
	Repo         string          `json:"repo,omitempty"`
	Branch       string          `json:"branch,omitempty"`
	Worktree     bool            `json:"worktree,omitempty"`
	Project      *SessionProject `json:"project,omitempty"`
	Issue        *IssueRef       `json:"issue,omitempty"` // the task it holds
	Title        string          `json:"title,omitempty"`
	State        string          `json:"state"`
	WaitReason   string          `json:"wait_reason,omitempty"`
	LastPrompt   string          `json:"last_prompt,omitempty"` // only the owner sees prompts
	LastUpdate   string          `json:"last_update,omitempty"`
	InputTokens  int64           `json:"input_tokens"`
	OutputTokens int64           `json:"output_tokens"`
	StartedAt    time.Time       `json:"started_at"`
	LastSeenAt   time.Time       `json:"last_seen_at"`
	EndedAt      *time.Time      `json:"ended_at,omitempty"`
	OpenRequests int             `json:"open_requests"`
	// Pending: what its last Stop said still runs ("2 background tasks"),
	// "?" when its CLI couldn't say (WP-D22).
	Pending    string     `json:"pending,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"` // it truly finished, and hasn't worked since
	// FollowUp: steps queued to run when it finishes (only its person sees it).
	FollowUp *FollowUpBrief `json:"follow_up,omitempty"`
	// Review: where its newest adversarial review has got to, while that
	// matters (WP-752).
	Review *SessionReview `json:"review,omitempty"`
	// Kind: "task" (a launcher bound it to Tasks with WP_TASK) or "yours"
	// (a person started it); "" for sessions recorded before WP-34.
	Kind  string   `json:"kind,omitempty"`
	Tasks []string `json:"tasks,omitempty"`
	// ContextTokens: the context its last model call carried (at its last Stop).
	ContextTokens int64 `json:"context_tokens"`
	// Cache: its prompt cache and what Waypoint decided about keeping it
	// warm (WP-192); nil when nothing is known.
	Cache *SessionCache `json:"cache,omitempty"`
	// T3ThreadID is the T3 Code thread id (T3CODE_THREAD_ID) hosting this
	// session, used to push messages via `t3 thread send` (WP-2361).
	T3ThreadID string `json:"t3_thread_id,omitempty"`
	// TmuxPane is the standalone tmux pane ("%<digits>") hosting this session
	// when running inside tmux (WP-2361).
	TmuxPane string `json:"tmux_pane,omitempty"`
	URL      string `json:"url"`

	userID    int64
	projectID sql.NullInt64
	issueID   sql.NullInt64
	stored    string
}

// SessionProject names a session's project.
type SessionProject struct {
	ID   int64  `json:"id"`
	Key  string `json:"key"`
	Name string `json:"name"`
}

// StopEndedByShip is a Stop's Reason when a hook ended the turn at wp ship,
// with the agent's --summary as its last message (WP-1093).
const StopEndedByShip = "ship"

// HookEvent is what one agent hook reports (the CLI's hook handler
// translates Claude Code's hook input into it). Events the server could not
// be reached with are sent later, in order, with At set to when they
// happened.
type HookEvent struct {
	// PromptSum: UserPromptSubmit: the SHA-256 of the whole prompt's
	// normalised text (PromptSum), which the hook computes from what it was
	// given. A hook that withholds the prompt (--no-prompts) sends TypedID
	// instead, and no digest. Empty: the server digests Prompt.
	PromptSum string `json:"prompt_sum,omitempty"`
	// TypedID: UserPromptSubmit from a hook that sends no prompt text or
	// digest (--no-prompts): the id of the pending record (PendingTypedPrompts)
	// whose digest it matched itself.
	TypedID int64 `json:"typed_id,omitempty"`
	// Key: one hook invocation's own key, the same on every attempt to post
	// it (the CLI's outbox sends the stored event again). A repeat of a
	// UserPromptSubmit with a key the server has already answered gets the
	// same answer and uses no further record. Empty (an older CLI): each
	// arrival is its own, as before.
	Key       string `json:"key,omitempty"`
	Event     string `json:"event"` // SessionStart, UserPromptSubmit, Notification, PermissionDenied, PreToolUse, PostToolUse, Stop, SubagentStart, SubagentStop, SessionEnd, PostCompact, ConfigChange, InstructionsLoaded, PostModelSwitch
	At        int64  `json:"at,omitempty"`
	SessionID string `json:"session_id"` // the CLI's
	Machine   string `json:"machine"`
	CLI       string `json:"cli,omitempty"`
	Cwd       string `json:"cwd,omitempty"`
	Repo      string `json:"repo,omitempty"`
	Branch    string `json:"branch,omitempty"`
	Worktree  bool   `json:"worktree,omitempty"`
	Root      string `json:"root,omitempty"` // the repository's main checkout, from git's common dir; "" in a bare clone's worktree, as a runner job's is (WP-2279)
	Model     string `json:"model,omitempty"`
	Source    string `json:"source,omitempty"` // SessionStart: startup, resume, clear, compact

	Prompt string `json:"prompt,omitempty"` // UserPromptSubmit (omitted with --no-prompts)
	// PromptWithheld: a typed prompt whose text the CLI left out (--no-prompts).
	// It is recorded as a prompt with no text and counted (WP-1470).
	PromptWithheld bool `json:"prompt_withheld,omitempty"`
	// NonHumanPrompt: UserPromptSubmit under --no-prompts whose withheld text
	// carried T3 Code's delegated-agent header (core.IsDelegatedPrompt).
	NonHumanPrompt bool   `json:"non_human_prompt,omitempty"`
	Title          string `json:"title,omitempty"`

	NotificationType string `json:"notification_type,omitempty"`
	Message          string `json:"message,omitempty"`

	LastMessage    string `json:"last_message,omitempty"` // Stop: the agent's final message
	StopHookActive bool   `json:"stop_hook_active,omitempty"`
	GuardStopped   bool   `json:"guard_stopped,omitempty"` // Stop: client quota-guard holds the session stopped until a person types
	ReadOnly       bool   `json:"read_only,omitempty"`     // Stop: read-only runner job
	InputTokens    int64  `json:"input_tokens,omitempty"`  // running totals for the session
	OutputTokens   int64  `json:"output_tokens,omitempty"`

	Tool         string          `json:"tool,omitempty"` // PermissionDenied, PreToolUse, PostToolUse
	ToolUseID    string          `json:"tool_use_id,omitempty"`
	ToolInput    json.RawMessage `json:"tool_input,omitempty"`
	ToolResponse json.RawMessage `json:"tool_response,omitempty"`
	// Reason: PermissionDenied's; on Stop, StopEndedByShip when a hook
	// ended the turn at wp ship (WP-1093).
	Reason string `json:"reason,omitempty"`

	AgentID   string `json:"agent_id,omitempty"` // SubagentStart/Stop
	AgentType string `json:"agent_type,omitempty"`
	// SubagentStop of an adversarial review the session ran itself
	// (WP-1089): what it was asked and what it reported, read from its
	// transcript by the hook, so the task's work log keeps it.
	AgentDescription string `json:"agent_description,omitempty"`
	AgentModel       string `json:"agent_model,omitempty"`
	AgentPrompt      string `json:"agent_prompt,omitempty"`
	AgentReport      string `json:"agent_report,omitempty"`
	EndReason        string `json:"end_reason,omitempty"`

	// Stop: what the agent still runs that can wake it (WP-D22); nil when
	// the CLI didn't say, so whether it finished can't be told.
	Pending *HookPending `json:"pending,omitempty"`
	// SessionStart: the runner job (start_session) that started it, from
	// WAYPOINT_FOLLOWUP in the hook's environment.
	SpawnedBy string `json:"spawned_by,omitempty"`
	// Task: WP_TASK in the hook's environment, KEY[,KEY…]: a launcher bound
	// the session to these tasks, so it is a task session (WP-34). Every
	// event carries it.
	Task string `json:"task,omitempty"`
	// T3ThreadID is T3CODE_THREAD_ID from the hook's environment (WP-2361).
	T3ThreadID string `json:"t3_thread_id,omitempty"`
	// TmuxPane is TMUX_PANE ("%<digits>") from the hook's environment (WP-2361).
	TmuxPane string `json:"tmux_pane,omitempty"`
	// ContextTokens: Stop and SessionEnd: the context the session's last
	// model call carried (input, cache reads and writes), from its transcript.
	ContextTokens int64 `json:"context_tokens,omitempty"`
	// CacheTTL: Stop: the prompt-cache tier the session's last calls wrote
	// ("1h", "5m"), from its transcript; "" when none said (WP-192).
	CacheTTL string `json:"cache_ttl,omitempty"`
	// Checkouts: Stop and SessionStart: the git state of the checkouts the
	// session works in (WP-567).
	Checkouts []HookCheckout `json:"checkouts,omitempty"`

	// What the session is running with, as the hook observed it (WP-1468).
	// PermissionMode and Effort ride on the events Claude Code gives them to
	// (UserPromptSubmit, Stop) and on the tool events the hook sends
	// (PermissionDenied, AskUserQuestion's PreToolUse and PostToolUse, a
	// watched Bash PostToolUse): a change mid-turn is otherwise recorded at the
	// next UserPromptSubmit or Stop, with that event's time; File, MemoryType and LoadReason
	// are InstructionsLoaded's; File and Source are ConfigChange's; FromModel
	// and RequestedModel are PostModelSwitch's (Model is its to_model).
	PermissionMode string `json:"permission_mode,omitempty"`
	Effort         string `json:"effort,omitempty"`
	FromModel      string `json:"from_model,omitempty"`
	RequestedModel string `json:"requested_model,omitempty"`
	File           string `json:"file,omitempty"`
	MemoryType     string `json:"memory_type,omitempty"`
	LoadReason     string `json:"load_reason,omitempty"`
	// Snapshot: SessionStart, PostCompact and ConfigChange carry the
	// inventory the CLI read on the machine.
	Snapshot *HookSnapshot `json:"snapshot,omitempty"`
	// Drops: what the CLI's outbox dropped since it last got through, by
	// "reason/event" (WP-ADR145 point 5).
	Drops map[string]int64 `json:"drops,omitempty"`
	// DropsID names one report of Drops (random, at most 64 characters), so
	// one the client sent again after a lost reply is counted once.
	DropsID string `json:"drops_id,omitempty"`
	// Citations carries stateless local file:line verification checks extracted
	// from the Stop message against the git workspace (WP-2277).
	Citations []alignment.CitationCheck `json:"citations,omitempty"`
	// SafetySignals carries provider safety classifier refusals or silent
	// requested-vs-served model mismatches observed from the local transcript
	// tail during a hook invocation (WP-2694).
	SafetySignals []modelwatch.HookSafetySignal `json:"safety_signals,omitempty"`
	// RecentCommands carries shell/tool commands executed during this turn
	// (extracted from the local transcript tail at Stop, redacted and omitted
	// under --no-prompts) so Model Watch can detect silent git-revert/subversion
	// even when the assistant omits it from prose (WP-2694).
	RecentCommands []string `json:"recent_commands,omitempty"`
	// ActiveModel carries the latest active main-thread model from the
	// transcript tail (distinct from WP-2228's weakest-model ev.Model) so Model
	// Watch compares against the live model after recovery (WP-2694).
	ActiveModel string `json:"active_model,omitempty"`

	quiet   bool
	typed   string
	kept    string
	advance *stepRow
	review  *reviewAsk
}

// HookPending is the background work a Stop reports: Claude Code's
// background_tasks (shells, subagents, monitors, workflows) and
// session_crons (crons and ScheduleWakeup wakeups).
type HookPending struct {
	Tasks []PendingTask `json:"tasks"`
	Crons []PendingCron `json:"crons"`
}

// PendingTask is one background task.
type PendingTask struct {
	Type        string `json:"type"`
	Status      string `json:"status"`
	Description string `json:"description,omitempty"`
}

// PendingCron is one cron or wakeup.
type PendingCron struct {
	Schedule  string `json:"schedule,omitempty"`
	Recurring bool   `json:"recurring,omitempty"`
	Prompt    string `json:"prompt,omitempty"`
}

// HookResult is the server's answer to a batch of hook events.
type HookResult struct {
	Session int64 `json:"session"`
	// Text is Deliver as the agent should read it.
	Text string `json:"text,omitempty"`
	// Deliver: for Stop and SessionStart, the decisions that arrived since
	// the agent asked. They are marked delivered by being returned.
	Deliver []*Request `json:"deliver,omitempty"`
	// Messages: queued prompts for the agent (WP-D22), delivered with Text.
	Messages []*SessionMessage `json:"messages,omitempty"`
	// Instructions: at a SessionStart or SubagentStart, the agent
	// instructions for this session (ADR146), for the hook to add to its
	// context.
	Instructions string `json:"instructions,omitempty"`
	// Await: at a Stop that set off a follow-up, how many seconds the hook
	// should wait for a message before letting the agent stop.
	Await int `json:"await,omitempty"`
	// Note: at a Stop, one line for the person, never the model (Claude
	// Code's systemMessage): the session is big after a finished task (WP-34).
	Note string `json:"note,omitempty"`
	// End: at a Stop of a task session that finished its tasks, the CLI
	// should end the session (WP-97).
	End bool `json:"end,omitempty"`
	// Block: at a UserPromptSubmit, the prompt goes no further. Claude Code
	// stops before any model call and shows this line to the person
	// (autopilot's keep, WP-ADR9).
	Block string `json:"block,omitempty"`
	// Pause: the person's pause that winds this session down, or null; the
	// hooks keep a local copy for the PreToolUse hooks (WP-146).
	Pause *AgentPause `json:"pause"`
	// Guard: the live quota guard's policy and hold, for the hooks' local
	// copy (WP-932); nil when it can't be read, which keeps their copy.
	Guard *GuardState `json:"guard,omitempty"`
	// EnvHosts: at a SessionStart or prompt in a repo, the hosts of its
	// projects' environments whose addresses a person set, for the guard's
	// local copy (WP-749, WP-1087); null otherwise, which leaves the copy as
	// it is.
	EnvHosts []string `json:"env_hosts"`
	// BundlePending is true when the session still has bundleable decisions or
	// Waypoint news after this hook ran (e.g. overflow decisions past the
	// prompt budget or active audit/check news not taken on UserPromptSubmit),
	// so the CLI keeps its Pending hint armed instead of throttling for 15s
	// (WP-1869).
	BundlePending bool `json:"bundle_pending,omitempty"`
	// DowngradeStop directs CLI hooks to immediately stop the session because
	// its model downgraded under the user's Model Watch policy (WP-2694).
	DowngradeStop *modelwatch.HookDowngradeDirective `json:"downgrade_stop,omitempty"`
	// DowngradeStopUnknown is true when the server could not verify active
	// downgrade stops (e.g., DB query error); hooks must NOT clear local stops.
	DowngradeStopUnknown bool `json:"downgrade_stop_unknown,omitempty"`
}

// SessionForHeader finds the actor's session from the X-Waypoint-Session
// value (the CLI's session id) and, if given, the machine. 0: none known
// (the hook has not registered it, or it isn't this person's).
func (s *Service) SessionForHeader(ctx context.Context, userID int64, cliID, machine string) int64 {
	if userID == 0 || cliID == "" || len(cliID) > 200 {
		return 0
	}
	key := fmt.Sprintf("%d|%s|%s", userID, machine, cliID)
	now := s.now()
	s.sessCache.mu.Lock()
	e, ok := s.sessCache.m[key]
	s.sessCache.mu.Unlock()
	if ok && now.Before(e.until) {
		return e.id
	}
	var id int64
	q := `SELECT id FROM agent_sessions WHERE user_id = ? AND cli_id = ?`
	args := []any{userID, cliID}
	if machine != "" {
		q += ` AND machine = ?`
		args = append(args, machine)
	}
	err := s.db.R.QueryRowContext(ctx, q+` ORDER BY last_seen_at DESC LIMIT 1`, args...).Scan(&id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0
	}
	if id == 0 {
		return 0
	}
	s.sessCache.mu.Lock()
	if s.sessCache.m == nil || len(s.sessCache.m) > 1000 {
		s.sessCache.m = map[string]sessionCacheEntry{}
	}
	s.sessCache.m[key] = sessionCacheEntry{id: id, until: now.Add(5 * time.Minute)}
	s.sessCache.mu.Unlock()
	return id
}

// t3ThreadIDRE matches T3 Code thread IDs (UUIDs and delegated thread IDs such
// as "thread:delegated-task:..."). Must start with an alphanumeric character so
// it can never be parsed as a CLI option by `t3 thread send`.
var t3ThreadIDRE = lazyre.New(`^[A-Za-z0-9][A-Za-z0-9_.:%-]{0,255}$`)

// tmuxPaneRE matches tmux pane ids ("%0", "%42", ...).
var tmuxPaneRE = lazyre.New(`^%[0-9]{1,10}$`)

// ValidT3ThreadID reports whether s is a valid T3 Code thread identifier.
func ValidT3ThreadID(s string) bool { return t3ThreadIDRE.MatchString(s) }

// ValidTmuxPane reports whether s is a valid tmux pane identifier ("%<digits>").
func ValidTmuxPane(s string) bool { return tmuxPaneRE.MatchString(s) }

func cleanT3ThreadID(s string) string {
	s = strings.TrimSpace(s)
	if !t3ThreadIDRE.MatchString(s) {
		return ""
	}
	return s
}

func cleanTmuxPane(s string) string {
	s = strings.TrimSpace(s)
	if !tmuxPaneRE.MatchString(s) {
		return ""
	}
	return s
}

// cliPolledSession reports whether x is any non-Claude coding agent harness
// (e.g. Antigravity, Codex, OpenCode, Gemini CLI) that does not use Claude
// Code's native inbox socket or ~/.claude/sessions/ autopilot restart path.
// It receives review findings via wp ship's AwaitShipNews while held, via T3
// thread push (`t3 thread send`) or standalone tmux pane push when unheld and
// a target is recorded, or via UserPromptSubmit hooks when available
// (WP-2021, WP-2139, WP-2361).
func cliPolledSession(x *AgentSession) bool {
	return x != nil && x.CLI != "" && x.CLI != "claude"
}

// maxActiveCLISessionsPerUser bounds how many currently active (working or
// waiting, seen within sessionIdleAfter) non-Claude CLI sessions one account
// can have when EnsureCLISession registers or revives one from an
// X-Waypoint-Session header on an API write, excluding idle and ended
// sessions (WP-2242). It guards that header path only: hooks (touchSession)
// are how a session reports itself, Claude's and others' alike, and are not
// capped, so the active count can pass this when hooks say sessions work.
const maxActiveCLISessionsPerUser = 64

// maxCLISessionsCreatedPerDay bounds how many non-Claude rows EnsureCLISession
// may create from headers for one account per sessionEndedAfter window,
// active or not. Rows hooks created don't count (agent_sessions.via_header).
const maxCLISessionsCreatedPerDay = 1024

// activeCapErr is the notice when maxActiveCLISessionsPerUser refuses a call.
var activeCapErr = fmt.Sprintf("active CLI session limit reached (%d active in %dm); end stale sessions so pre-PR review can run",
	maxActiveCLISessionsPerUser, int(sessionIdleAfter/time.Minute))

// cliSessionTouchEvery bounds how often CLI header activity writes last_seen_at
// to agent_sessions; shorter than liveSessionFresh so repeated CLI calls keep
// the session fresh without a cache-staleness cliff (WP-2458).
const cliSessionTouchEvery = time.Minute

// CLISessionContext carries the session identity and working context headers
// sent by a non-Claude CLI on API writes (WP-2021, WP-2228, WP-2361, WP-2458).
type CLISessionContext struct {
	CLIID    string
	Machine  string
	CLI      string
	Cwd      string
	Model    string
	Effort   string
	T3Thread string
	TmuxPane string
	Branch   string
	Repo     string
}

func cleanSessionGitField(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 200 {
		return ""
	}
	return s
}

func cleanSessionBranchHeader(s string) string {
	s = cleanSessionGitField(s)
	if strings.HasPrefix(s, "(detached ") {
		return ""
	}
	return s
}

// EnsureCLISession returns (creating if absent) the lightweight agent_sessions
// row for a non-Claude agent harness identified by X-Waypoint-Session and
// X-Waypoint-Session-CLI (WP-2021). Claude Code sessions still register via
// SessionStart hooks.
func (s *Service) EnsureCLISession(ctx context.Context, actor *Actor, cliID, machine, cliName, cwd string) int64 {
	return s.EnsureCLISessionWithContext(ctx, actor, CLISessionContext{
		CLIID: cliID, Machine: machine, CLI: cliName, Cwd: cwd,
	})
}

// EnsureCLISessionWithModel is EnsureCLISession with the model and reasoning
// effort the CLI read from the local harness transcript (X-Waypoint-Model /
// X-Waypoint-Effort; WP-2228). The headers and the hooks are both sent by
// the agent's own wp under its own token, so they are held to one rule
// (WP-2036, WP:R-569), the one touchSession applies to hooks: the first model
// claimed for a session establishes it, whichever arrives first; after that a
// claim may only lower it; and a session that stopped with no model
// (model_unknown) stays unknown. Treating the header as less trustworthy than
// a SessionStart hook would protect nothing, since a hook can open a fresh
// session with any model, and it left sessions without hooks unranked.
// Neither channel is attested, so an agent crafting requests under its own
// token can open a session ranked as any model, on the base branch through
// a SessionStart hook; WP-2246 tracks attesting the model. Efforts are only
// recorded, and rejecterModel takes the lowest, so they can't raise rank.
func (s *Service) EnsureCLISessionWithModel(ctx context.Context, actor *Actor, cliID, machine, cliName, cwd, model, effort string) int64 {
	return s.EnsureCLISessionWithContext(ctx, actor, CLISessionContext{
		CLIID: cliID, Machine: machine, CLI: cliName, Cwd: cwd, Model: model, Effort: effort,
	})
}

// EnsureCLISessionWithDelivery is EnsureCLISessionWithModel plus the session's
// push delivery targets (X-Waypoint-T3-Thread and X-Waypoint-Tmux-Pane; WP-2361).
func (s *Service) EnsureCLISessionWithDelivery(ctx context.Context, actor *Actor, cliID, machine, cliName, cwd, model, effort, t3Thread, tmuxPane string) int64 {
	return s.EnsureCLISessionWithContext(ctx, actor, CLISessionContext{
		CLIID: cliID, Machine: machine, CLI: cliName, Cwd: cwd,
		Model: model, Effort: effort, T3Thread: t3Thread, TmuxPane: tmuxPane,
	})
}

// EnsureCLISessionWithContext returns (creating if absent) the agent_sessions
// row for a non-Claude agent harness, recording delivery targets, model/effort,
// and git branch/repo context while refreshing last_seen_at at least every
// cliSessionTouchEvery (WP-2021, WP-2228, WP-2361, WP-2458).
func (s *Service) EnsureCLISessionWithContext(ctx context.Context, actor *Actor, in CLISessionContext) int64 {
	if actor == nil || actor.User == nil || actor.User.ID == 0 || !actor.IsAgent() || actor.RunnerJob != 0 {
		return 0
	}
	cliID := strings.TrimSpace(in.CLIID)
	cliName := strings.ToLower(strings.TrimSpace(in.CLI))
	if cliID == "" || len(cliID) > 200 || cliName == "" || cliName == "claude" || len(cliName) > 40 {
		return 0
	}
	machine := cmp(strings.TrimSpace(in.Machine), "unknown")
	if len(machine) > 120 {
		machine = machine[:120]
	}
	cwd := in.Cwd
	if len(cwd) > 500 {
		cwd = ""
	}
	model := strings.TrimSpace(in.Model)
	if len(model) > 100 || strings.EqualFold(model, "auto") {
		model = ""
	}
	effort := strings.ToLower(strings.TrimSpace(in.Effort))
	if !slices.Contains(strength.Efforts, effort) {
		effort = ""
	}
	if effort == "" && model != "" {
		effort = strength.Parse(model, "").Effort
	}
	t3Thread := cleanT3ThreadID(in.T3Thread)
	tmuxPane := cleanTmuxPane(in.TmuxPane)
	if t3Thread != "" {
		// T3 and standalone tmux are mutually exclusive delivery targets.
		tmuxPane = ""
	}
	branch := cleanSessionBranchHeader(in.Branch)
	repo := cleanSessionGitField(in.Repo)
	key := fmt.Sprintf("%d|%s|%s", actor.User.ID, machine, cliID)
	now := s.now()
	s.sessCache.mu.Lock()
	e, ok := s.sessCache.m[key]
	s.sessCache.mu.Unlock()
	if ok && e.ensured && now.Before(e.until) && !e.touchedAt.IsZero() && now.Sub(e.touchedAt) < cliSessionTouchEvery &&
		(model == "" || model == e.model || model == e.reqModel) &&
		(effort == "" || effort == e.effort || effort == e.reqEffort) &&
		(t3Thread == "" || t3Thread == e.t3Thread || t3Thread == e.reqT3) &&
		(tmuxPane == "" || tmuxPane == e.tmuxPane || tmuxPane == e.reqPane) &&
		(branch == "" || branch == e.branch) &&
		(repo == "" || strings.EqualFold(repo, e.repo)) {
		actor.SessionErr = ""
		return e.id
	}
	var id int64
	// capErr is the refusal shown to the caller when a cap stops the call;
	// existed says the row was there before, so a failure here is not an
	// insert race SessionForHeader could recover from.
	var capErr string
	var recordedModel, recordedEffort, recordedT3, recordedPane, recordedBranch, recordedRepo string
	var existed bool
	at := now.UnixMilli()
	agent := agentLabel(actor, cliName)
	err := s.write(ctx, actor, func(t *tx) error {
		activeCutoff := now.Add(-sessionIdleAfter).UnixMilli()
		countActive := func() (int, error) {
			var n int
			err := t.QueryRowContext(ctx, `SELECT count(*) FROM agent_sessions WHERE user_id = ? AND cli != 'claude' AND ended_at IS NULL AND state NOT IN (?, ?) AND last_seen_at > ?`,
				actor.User.ID, SessionIdle, SessionEnded, activeCutoff).Scan(&n)
			return n, err
		}
		var curState, existingCLI, existingModel, existingT3, existingPane, existingCwd, existingBranch, existingRepo string
		var curEnded, existingProject sql.NullInt64
		var curSeen int64
		if err := t.QueryRowContext(ctx, `SELECT id, state, ended_at, last_seen_at, cli, model, t3_thread_id, tmux_pane, cwd, branch, repo, project_id FROM agent_sessions WHERE user_id = ? AND machine = ? AND cli_id = ?`, actor.User.ID, machine, cliID).
			Scan(&id, &curState, &curEnded, &curSeen, &existingCLI, &existingModel, &existingT3, &existingPane, &existingCwd, &existingBranch, &existingRepo, &existingProject); err == nil && id != 0 {
			existed = true
			counted := !curEnded.Valid && curState != SessionIdle && curState != SessionEnded && curSeen > activeCutoff
			if !counted {
				// Reviving an idle/ended/stale row makes it active again, so it
				// must fit under the cap like a new registration.
				n, err := countActive()
				if err != nil {
					return err
				}
				if n >= maxActiveCLISessionsPerUser {
					capErr = activeCapErr
					id = 0
					return nil
				}
			}
			recordedModel = existingModel
			recordedT3 = existingT3
			recordedPane = existingPane
			recordedBranch = existingBranch
			recordedRepo = existingRepo
			sets, args := seenSets(at)
			sets = append(sets, "ended_at = NULL", "state = 'working'")
			if cwd != "" && cwd != existingCwd {
				sets = append(sets, "cwd = ?")
				args = append(args, cwd)
			}
			if branch != "" && branch != existingBranch {
				sets = append(sets, "branch = ?")
				args = append(args, branch)
				recordedBranch = branch
			}
			if (repo != "" && !strings.EqualFold(repo, existingRepo)) || (repo != "" && !existingProject.Valid) {
				sets = append(sets, "repo = ?")
				args = append(args, repo)
				recordedRepo = repo
				var pid sql.NullInt64
				if p := s.projectForRepo(ctx, t, actor, repo); p != 0 {
					pid = sql.NullInt64{Int64: p, Valid: true}
				}
				sets = append(sets, "project_id = ?")
				args = append(args, nullInt(ptrInt(pid)))
			}
			if t3Thread != "" && existingT3 == "" {
				sets = append(sets, "t3_thread_id = ?")
				args = append(args, t3Thread)
				recordedT3 = t3Thread
				if existingPane != "" {
					sets = append(sets, "tmux_pane = ''")
					recordedPane = ""
				}
			}
			if tmuxPane != "" && existingPane == "" && recordedT3 == "" {
				sets = append(sets, "tmux_pane = ?")
				args = append(args, tmuxPane)
				recordedPane = tmuxPane
			}
			obsModel := false
			if model != "" && model != existingModel && existingCLI != "" && existingCLI != "claude" {
				allow := false
				if existingModel == "" {
					locked, err := modelUnknownLocked(ctx, t, id)
					if err != nil {
						return err
					}
					allow = !locked
				} else {
					allow = weakerRejecter(resolveStrengthAtQ(ctx, t, strength.Parse(model, ""), at), resolveStrengthAtQ(ctx, t, strength.Parse(existingModel, ""), at))
				}
				if allow {
					sets = append(sets, "model = ?")
					args = append(args, model)
					recordedModel = model
					obsModel = true
				}
			}
			// #nosec G202 -- fixed column assignments; values are bound
			if _, err := t.ExecContext(ctx, `UPDATE agent_sessions SET `+strings.Join(sets, ", ")+` WHERE id = ?`, append(args, id)...); err != nil {
				return err
			}
			src := "cli:" + cliName
			if obsModel {
				if err := s.observeValue(ctx, t, id, at, "model", recordedModel, src, map[string]string{}); err != nil {
					return err
				}
			}
			if effort != "" && (obsModel || (existingCLI != "" && existingCLI != "claude" && (model == "" || model == existingModel))) {
				if err := s.observeValue(ctx, t, id, at, "effort", effort, src, nil); err != nil {
					return err
				}
				recordedEffort = effort
			}
			return nil
		}
		active, err := countActive()
		if err != nil {
			return err
		}
		if active >= maxActiveCLISessionsPerUser {
			capErr = activeCapErr
			return nil
		}
		// Hard bound on header-registered rows regardless of idleness:
		// short-lived rows stop counting as active but are never pruned. Rows
		// hooks created are real sessions and don't count (via_header = 0).
		var created int
		if err := t.QueryRowContext(ctx, `SELECT count(*) FROM agent_sessions WHERE user_id = ? AND via_header = 1 AND cli != 'claude' AND started_at > ?`,
			actor.User.ID, now.Add(-sessionEndedAfter).UnixMilli()).Scan(&created); err != nil {
			return err
		}
		if created >= maxCLISessionsCreatedPerDay {
			capErr = fmt.Sprintf("CLI session limit reached (%d new sessions in 24h); reuse a session id so pre-PR review can run", maxCLISessionsCreatedPerDay)
			return nil
		}
		var projectID sql.NullInt64
		if repo != "" {
			if p := s.projectForRepo(ctx, t, actor, repo); p != 0 {
				projectID = sql.NullInt64{Int64: p, Valid: true}
			}
		}
		res, err := t.ExecContext(ctx, `INSERT INTO agent_sessions(user_id, machine, cli_id, cli, agent, model, cwd, repo, branch, project_id, state, started_at, last_seen_at, kind, started_server, started_wp, via_header, t3_thread_id, tmux_pane)
			VALUES (?,?,?,?,?,?,?,?,?,?,'working',?,?,?, ?,?, 1, ?, ?)`,
			actor.User.ID, machine, cliID, cliName, agent, model, cwd, repo, branch, nullInt(ptrInt(projectID)), at, at, SessionYours, s.cfg.Version, actor.ClientVersion, t3Thread, tmuxPane)
		if err != nil {
			return err
		}
		id, _ = res.LastInsertId()
		recordedT3 = t3Thread
		recordedPane = tmuxPane
		recordedBranch = branch
		recordedRepo = repo
		src := "cli:" + cliName
		if model != "" {
			if err := s.observeValue(ctx, t, id, at, "model", model, src, map[string]string{}); err != nil {
				return err
			}
			recordedModel = model
		}
		if effort != "" {
			if err := s.observeValue(ctx, t, id, at, "effort", effort, src, nil); err != nil {
				return err
			}
			recordedEffort = effort
		}
		t.emit(sessionEvent(EvSessionStarted, &AgentSession{
			ID: id, userID: actor.User.ID, Machine: machine, CLIID: cliID, CLI: cliName,
			Agent: agent, Model: model, Cwd: cwd, Repo: repo, Branch: branch, projectID: projectID,
			State: SessionWorking, Kind: SessionYours, T3ThreadID: t3Thread, TmuxPane: tmuxPane,
		}, nil))
		return nil
	})
	if err != nil || id == 0 {
		// Only a failed insert can be a lost race with a concurrent insert of
		// the same row. A cap refusal (of a new row or of reviving an idle
		// one) must not be undone by handing back the existing id, nor may an
		// error while cap-checking an existing row (WP-2242).
		if capErr == "" && !existed {
			if existing := s.SessionForHeader(ctx, actor.User.ID, cliID, machine); existing != 0 {
				actor.SessionErr = ""
				return existing
			}
		}
		switch {
		case capErr != "":
			s.log.WarnContext(ctx, "CLI session cap reached; session not registered",
				"user", actor.User.ID, "cli", cliName, "machine", machine, "limit", maxActiveCLISessionsPerUser, "reason", capErr)
			actor.SessionErr = capErr
		case err != nil:
			s.log.WarnContext(ctx, "register CLI session failed",
				"user", actor.User.ID, "cli", cliName, "machine", machine, "err", err)
			actor.SessionErr = "couldn't register this agent session"
		}
		return 0
	}
	actor.SessionErr = ""
	s.sessCache.mu.Lock()
	if s.sessCache.m == nil || len(s.sessCache.m) > 1000 {
		s.sessCache.m = map[string]sessionCacheEntry{}
	}
	s.sessCache.m[key] = sessionCacheEntry{
		id: id, model: recordedModel, effort: recordedEffort,
		reqModel: model, reqEffort: effort,
		t3Thread: recordedT3, tmuxPane: recordedPane, reqT3: t3Thread, reqPane: tmuxPane,
		branch: recordedBranch, repo: recordedRepo,
		touchedAt: now, until: now.Add(5 * time.Minute), ensured: true, working: true,
	}
	s.sessCache.mu.Unlock()
	return id
}

// ObserveSessionHeaderModel records a session's model and effort reported in
// X-Waypoint-Model / X-Waypoint-Effort headers for an already-registered
// session (such as a Claude Code session whose SessionStart omitted model,
// WP-2335). Unlike EnsureCLISessionWithModel, it never creates a session row;
// it enforces the same rules: the first claim establishes the model, a later
// one may only lower it, and a session locked model_unknown stays unknown.
// Only non-Claude sessions are ever locked (recordObserved), so a Claude
// session that stopped without a model is still filled here (WP-2036, WP-2228).
// A runner job's request says this only of the session its own CLI runs
// (agent_sessions.runner_job): the header can name any session of its owner's,
// and a job must not change what a person's live session is recorded as.
func (s *Service) ObserveSessionHeaderModel(ctx context.Context, actor *Actor, sessionID int64, cliID, machine, model, effort string) {
	if actor == nil || actor.User == nil || actor.User.ID == 0 || !actor.IsAgent() || sessionID == 0 {
		return
	}
	model = strings.TrimSpace(model)
	if len(model) > 100 || strings.EqualFold(model, "auto") {
		model = ""
	}
	effort = strings.ToLower(strings.TrimSpace(effort))
	if !slices.Contains(strength.Efforts, effort) {
		effort = ""
	}
	if effort == "" && model != "" {
		effort = strength.Parse(model, "").Effort
	}
	if model == "" && effort == "" {
		return
	}
	key := fmt.Sprintf("%d|%s|%s", actor.User.ID, strings.TrimSpace(machine), strings.TrimSpace(cliID))
	now := s.now()
	s.sessCache.mu.Lock()
	e, ok := s.sessCache.m[key]
	s.sessCache.mu.Unlock()
	if ok && e.id == sessionID && now.Before(e.until) && (model == "" || model == e.model || model == e.reqModel) && (effort == "" || effort == e.effort || effort == e.reqEffort) {
		return
	}
	if actor.RunnerJob != 0 {
		own, err := found(s.db.R.QueryRowContext(ctx, `SELECT 1 FROM agent_sessions WHERE id = ? AND user_id = ? AND runner_job = ?`, sessionID, actor.User.ID, actor.RunnerJob))
		if err != nil || !own {
			return
		}
	}
	if model != "" {
		// An ended session takes no first model, and that refusal isn't cached
		// (below): find it with a read, so one that keeps calling wp doesn't
		// open a write transaction each time (audit 4787.1).
		refused, err := found(s.db.R.QueryRowContext(ctx, `SELECT 1 FROM agent_sessions WHERE id = ? AND user_id = ? AND model = '' AND (state = ? OR ended_at IS NOT NULL)`, sessionID, actor.User.ID, SessionEnded))
		if err == nil && refused {
			return
		}
	}
	var recordedModel, recordedEffort string
	var ended bool // it ended since that read
	at := now.UnixMilli()
	err := s.write(ctx, actor, func(t *tx) error {
		var existingCLI, existingModel, existingState string
		var existingEnded sql.NullInt64
		if err := t.QueryRowContext(ctx, `SELECT cli, model, state, ended_at FROM agent_sessions WHERE id = ? AND user_id = ?`, sessionID, actor.User.ID).Scan(&existingCLI, &existingModel, &existingState, &existingEnded); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		recordedModel = existingModel
		obsModel := false
		if model != "" && model != existingModel {
			allow := false
			if existingModel == "" {
				if ended = existingState == SessionEnded || existingEnded.Valid; !ended {
					locked, err := modelUnknownLocked(ctx, t, sessionID)
					if err != nil {
						return err
					}
					allow = !locked
				}
			} else {
				allow = weakerRejecter(resolveStrengthAtQ(ctx, t, strength.Parse(model, ""), at), resolveStrengthAtQ(ctx, t, strength.Parse(existingModel, ""), at))
			}
			if allow {
				if _, err := t.ExecContext(ctx, `UPDATE agent_sessions SET model = ? WHERE id = ?`, model, sessionID); err != nil {
					return err
				}
				recordedModel = model
				obsModel = true
			}
		}
		src := "cli:" + cmp(strings.TrimSpace(existingCLI), "claude")
		if obsModel {
			if err := s.observeValue(ctx, t, sessionID, at, "model", recordedModel, src, map[string]string{}); err != nil {
				return err
			}
		}
		if effort != "" && (obsModel || model == "" || model == existingModel) {
			if err := s.observeValue(ctx, t, sessionID, at, "effort", effort, src, nil); err != nil {
				return err
			}
			recordedEffort = effort
		}
		return nil
	})
	if err != nil {
		s.log.WarnContext(ctx, "observe session header model failed", "session", sessionID, "err", err)
		return
	}
	if ended {
		// Not cached: a resume reopens the session, and the same header must
		// then fill its model at once.
		return
	}
	s.sessCache.mu.Lock()
	if s.sessCache.m == nil || len(s.sessCache.m) > 1000 {
		s.sessCache.m = map[string]sessionCacheEntry{}
	}
	cur := s.sessCache.m[key]
	if cur.id != sessionID {
		cur = sessionCacheEntry{id: sessionID}
	}
	cur.model, cur.effort, cur.reqModel, cur.reqEffort = recordedModel, recordedEffort, model, effort
	cur.until = now.Add(5 * time.Minute)
	s.sessCache.m[key] = cur
	s.sessCache.mu.Unlock()
}

// RecordSessionActivity refreshes last_seen_at and the git context of an
// already-registered session on CLI API calls (WP-2361, WP-2458), at most once
// per cliSessionTouchEvery unless the branch or repo changed. It only
// refreshes a session already in the working state: the CLI's hooks say
// whether it is working, waiting or idle, and an API call, read or write,
// never changes that. (A non-Claude write is routed by the API to
// EnsureCLISessionWithContext, not here, and that registration path does
// revive a row.)
func (s *Service) RecordSessionActivity(ctx context.Context, actor *Actor, sessionID int64, cliID, machine, branch, repo string) {
	if actor == nil || actor.User == nil || actor.User.ID == 0 || actor.RunnerJob != 0 || sessionID == 0 {
		return
	}
	branch = cleanSessionBranchHeader(branch)
	repo = cleanSessionGitField(repo)
	key := fmt.Sprintf("%d|%s|%s", actor.User.ID, strings.TrimSpace(machine), strings.TrimSpace(cliID))
	now := s.now()
	s.sessCache.mu.Lock()
	e, ok := s.sessCache.m[key]
	s.sessCache.mu.Unlock()
	if ok && e.id == sessionID && !e.touchedAt.IsZero() && now.Sub(e.touchedAt) < cliSessionTouchEvery &&
		(!e.working || (branch == "" || branch == e.branch) && (repo == "" || strings.EqualFold(repo, e.repo))) {
		return
	}
	// Look without the write lock first: a session that isn't working has
	// nothing to record.
	var state, curBranch, curRepo string
	var ended sql.NullInt64
	if err := s.db.R.QueryRowContext(ctx, `SELECT state, ended_at, branch, repo FROM agent_sessions WHERE id = ? AND user_id = ?`, sessionID, actor.User.ID).
		Scan(&state, &ended, &curBranch, &curRepo); err != nil {
		return
	}
	working := !ended.Valid && state == SessionWorking
	if working {
		var err error
		if curBranch, curRepo, working, err = s.refreshWorkingSession(ctx, actor, sessionID, branch, repo, now); err != nil {
			return
		}
	}
	s.cacheSessionActivity(key, sessionID, curBranch, curRepo, working, now)
}

// HeartbeatSession records an explicit liveness heartbeat for the calling
// agent session (e.g. while `wp test` or `wp slot run` waits for a local slot
// or runs tests; WP-2458). Like RecordSessionActivity it only refreshes a
// session that is working: a test left running in the background doesn't make
// a session that stopped or waits for a person look busy.
func (s *Service) HeartbeatSession(ctx context.Context, actor *Actor, cliID, machine, branch, repo string) error {
	if actor == nil || actor.User == nil || actor.User.ID == 0 {
		return ErrUnauthorized
	}
	if !actor.IsAgent() || actor.RunnerJob != 0 {
		return ErrForbidden
	}
	if actor.Session == 0 {
		return invalid("no active session")
	}
	now := s.now()
	recBranch, recRepo, working, err := s.refreshWorkingSession(ctx, actor, actor.Session, cleanSessionBranchHeader(branch), cleanSessionGitField(repo), now)
	if errors.Is(err, sql.ErrNoRows) {
		return notFound("session")
	}
	if err != nil {
		return err
	}
	if cliID = strings.TrimSpace(cliID); working && cliID != "" {
		s.cacheSessionActivity(fmt.Sprintf("%d|%s|%s", actor.User.ID, strings.TrimSpace(machine), cliID), actor.Session, recBranch, recRepo, true, now)
	}
	return nil
}

// refreshWorkingSession sets last_seen_at, and the branch and repo if given,
// of a session in the working state. It returns what the row then holds, and
// whether it was working; any other session is left as it is.
func (s *Service) refreshWorkingSession(ctx context.Context, actor *Actor, sessionID int64, branch, repo string, now time.Time) (curBranch, curRepo string, working bool, err error) {
	err = s.write(ctx, actor, func(t *tx) error {
		var state string
		var ended, project sql.NullInt64
		if err := t.QueryRowContext(ctx, `SELECT state, ended_at, branch, repo, project_id FROM agent_sessions WHERE id = ? AND user_id = ?`, sessionID, actor.User.ID).
			Scan(&state, &ended, &curBranch, &curRepo, &project); err != nil {
			return err
		}
		if working = !ended.Valid && state == SessionWorking; !working {
			return nil
		}
		sets, args := seenSets(now.UnixMilli())
		if branch != "" && branch != curBranch {
			sets, args = append(sets, "branch = ?"), append(args, branch)
			curBranch = branch
		}
		if repo != "" && (!strings.EqualFold(repo, curRepo) || !project.Valid) {
			var pid sql.NullInt64
			if p := s.projectForRepo(ctx, t, actor, repo); p != 0 {
				pid = sql.NullInt64{Int64: p, Valid: true}
			}
			sets, args = append(sets, "repo = ?", "project_id = ?"), append(args, repo, nullInt(ptrInt(pid)))
			curRepo = repo
		}
		// #nosec G202 -- fixed column assignments; values are bound
		_, err := t.ExecContext(ctx, `UPDATE agent_sessions SET `+strings.Join(sets, ", ")+` WHERE id = ? AND user_id = ?`, append(args, sessionID, actor.User.ID)...)
		return err
	})
	return curBranch, curRepo, working, err
}

// cacheSessionActivity notes what a session's row held at now, for
// RecordSessionActivity. It leaves the entry's until alone: the other values
// cached there were not read again.
func (s *Service) cacheSessionActivity(key string, sessionID int64, branch, repo string, working bool, now time.Time) {
	s.sessCache.mu.Lock()
	defer s.sessCache.mu.Unlock()
	if s.sessCache.m == nil || len(s.sessCache.m) > 1000 {
		s.sessCache.m = map[string]sessionCacheEntry{}
	}
	cur := s.sessCache.m[key]
	if cur.id != sessionID {
		cur = sessionCacheEntry{id: sessionID}
	}
	cur.branch, cur.repo, cur.working, cur.touchedAt = branch, repo, working, now
	s.sessCache.m[key] = cur
}

// invalidateSessionCache drops cached entries for a session whose state changed
// via hook (Stop / SessionEnd) so subsequent calls do not rely on stale state.
func (s *Service) invalidateSessionCache(userID int64, machine, cliID string) {
	if userID == 0 || cliID == "" {
		return
	}
	m := strings.TrimSpace(machine)
	id := strings.TrimSpace(cliID)
	s.sessCache.mu.Lock()
	delete(s.sessCache.m, fmt.Sprintf("%d|%s|%s", userID, m, id))
	delete(s.sessCache.m, fmt.Sprintf("%d|unknown|%s", userID, id))
	delete(s.sessCache.m, fmt.Sprintf("%d||%s", userID, id))
	s.sessCache.mu.Unlock()
}

// RecordSessionDelivery records X-Waypoint-T3-Thread and X-Waypoint-Tmux-Pane
// headers on an already-registered session (e.g. a Claude session hosted in T3
// or a non-Claude session on a read/ship-news call; WP-2361). Cached via
// sessCache so repeated identical headers incur no DB write.
func (s *Service) RecordSessionDelivery(ctx context.Context, actor *Actor, sessionID int64, cliID, machine, t3Thread, tmuxPane string) {
	if actor == nil || actor.User == nil || actor.User.ID == 0 || actor.RunnerJob != 0 || sessionID == 0 {
		return
	}
	t3Thread = cleanT3ThreadID(t3Thread)
	tmuxPane = cleanTmuxPane(tmuxPane)
	if t3Thread != "" {
		tmuxPane = ""
	}
	if t3Thread == "" && tmuxPane == "" {
		return
	}
	key := fmt.Sprintf("%d|%s|%s", actor.User.ID, strings.TrimSpace(machine), strings.TrimSpace(cliID))
	now := s.now()
	s.sessCache.mu.Lock()
	e, ok := s.sessCache.m[key]
	s.sessCache.mu.Unlock()
	if ok && e.id == sessionID && now.Before(e.until) &&
		(t3Thread == "" || t3Thread == e.t3Thread || t3Thread == e.reqT3) &&
		(tmuxPane == "" || tmuxPane == e.tmuxPane || tmuxPane == e.reqPane) {
		return
	}
	var recT3, recPane string
	err := s.write(ctx, actor, func(t *tx) error {
		var curT3, curPane string
		if err := t.QueryRowContext(ctx, `SELECT t3_thread_id, tmux_pane FROM agent_sessions WHERE id = ? AND user_id = ?`, sessionID, actor.User.ID).Scan(&curT3, &curPane); err != nil {
			return err
		}
		recT3, recPane = curT3, curPane
		var sets []string
		var args []any
		if t3Thread != "" && curT3 == "" {
			sets, args = append(sets, "t3_thread_id = ?"), append(args, t3Thread)
			recT3 = t3Thread
			if curPane != "" {
				sets = append(sets, "tmux_pane = ''")
				recPane = ""
			}
		}
		if tmuxPane != "" && curPane == "" && recT3 == "" {
			sets, args = append(sets, "tmux_pane = ?"), append(args, tmuxPane)
			recPane = tmuxPane
		}
		if len(sets) == 0 {
			return nil
		}
		// #nosec G202 -- fixed column assignments; values are bound
		_, err := t.ExecContext(ctx, `UPDATE agent_sessions SET `+strings.Join(sets, ", ")+` WHERE id = ? AND user_id = ?`, append(args, sessionID, actor.User.ID)...)
		return err
	})
	if err != nil {
		return
	}
	s.sessCache.mu.Lock()
	if s.sessCache.m == nil || len(s.sessCache.m) > 1000 {
		s.sessCache.m = map[string]sessionCacheEntry{}
	}
	if cur, exists := s.sessCache.m[key]; exists && cur.id == sessionID {
		cur.t3Thread = recT3
		cur.tmuxPane = recPane
		if t3Thread != "" {
			cur.reqT3 = t3Thread
		}
		if tmuxPane != "" {
			cur.reqPane = tmuxPane
		}
		cur.until = now.Add(5 * time.Minute)
		s.sessCache.m[key] = cur
	} else {
		s.sessCache.m[key] = sessionCacheEntry{id: sessionID, t3Thread: recT3, tmuxPane: recPane, reqT3: t3Thread, reqPane: tmuxPane, until: now.Add(5 * time.Minute)}
	}
	s.sessCache.mu.Unlock()
}

type sessionCache struct {
	mu sync.Mutex
	m  map[string]sessionCacheEntry
}

// modelUnknownLocked reports whether a non-Claude session stopped before any
// model was recorded for it (recordObserved's model_unknown): no later claim,
// from a hook or the CLI headers, may then fill its model (WP-2036). Claude
// sessions are never locked (WP-2335).
func modelUnknownLocked(ctx context.Context, t *tx, id int64) (bool, error) {
	return found(t.QueryRowContext(ctx, `SELECT 1 FROM session_observed WHERE session_id = ? AND kind = 'model_unknown' LIMIT 1`, id))
}

type sessionCacheEntry struct {
	id     int64
	model  string
	effort string
	// reqModel/reqEffort are the last values asked for, so a refused
	// (non-downgrade) request is not retried against the DB on every call.
	reqModel  string
	reqEffort string
	t3Thread  string
	tmuxPane  string
	reqT3     string
	reqPane   string
	branch    string
	repo      string
	touchedAt time.Time
	until     time.Time
	// ensured: EnsureCLISession registered or revived the row under the
	// active cap. A lookup-only entry from SessionForHeader may name an idle
	// row, so EnsureCLISession must not short-circuit on it (WP-2242).
	ensured bool
	working bool
}

const sessionCols = `s.id, s.user_id, s.machine, s.cli_id, s.cli, s.agent, s.model, s.cwd, s.repo, s.branch, s.worktree, s.project_id, s.issue_id,
	s.title, s.state, s.wait_reason, s.last_prompt, s.last_update, s.input_tokens, s.output_tokens, s.started_at, s.last_seen_at, s.ended_at,
	s.pending, s.finished_at, s.kind, s.task_keys, s.context_tokens, s.cache_ttl, s.warm_state, s.warm_note, s.warm_pings, s.warm_at, s.t3_thread_id, s.tmux_pane`

func scanSession(sc interface{ Scan(...any) error }, nowMS int64) (*AgentSession, error) {
	var x AgentSession
	var wt int
	var started, seen int64
	var ended, finished, warmAt sql.NullInt64
	var taskKeys string
	var c SessionCache
	if err := sc.Scan(&x.ID, &x.userID, &x.Machine, &x.CLIID, &x.CLI, &x.Agent, &x.Model, &x.Cwd, &x.Repo, &x.Branch, &wt, &x.projectID, &x.issueID,
		&x.Title, &x.stored, &x.WaitReason, &x.LastPrompt, &x.LastUpdate, &x.InputTokens, &x.OutputTokens, &started, &seen, &ended,
		&x.Pending, &finished, &x.Kind, &taskKeys, &x.ContextTokens, &c.TTL, &c.Decision, &c.Note, &c.Pings, &warmAt, &x.T3ThreadID, &x.TmuxPane); err != nil {
		return nil, err
	}
	if c.TTL != "" || c.Decision != "" {
		if c.Decision == warmInPing {
			c.Decision = warmPinged
		}
		c.At = ptrTime(warmAt)
		x.Cache = &c
	}
	x.Tasks = splitTaskKeys(taskKeys)
	x.Worktree = wt != 0
	x.StartedAt, x.LastSeenAt, x.EndedAt, x.FinishedAt = msTime(started), msTime(seen), ptrTime(ended), ptrTime(finished)
	x.State = sessionState(x.stored, seen, nowMS)
	if x.State != SessionWaiting {
		x.WaitReason = ""
	}
	x.URL = fmt.Sprintf("/agents/sessions/%d", x.ID)
	return &x, nil
}

// sessionMeta fills the people, projects, tasks and open-request counts of a
// list of sessions in batched queries, and hides what the viewer may not see.
func (s *Service) sessionMeta(ctx context.Context, actor *Actor, list []*AgentSession) error {
	if len(list) == 0 {
		return nil
	}
	ids := make([]int64, len(list))
	var projects, issues []int64
	for n, x := range list {
		ids[n] = x.ID
		if x.projectID.Valid {
			projects = append(projects, x.projectID.Int64)
		}
		if x.issueID.Valid {
			issues = append(issues, x.issueID.Int64)
		}
	}
	people := map[int64]*UserRef{}
	pnames := map[int64]*SessionProject{}
	if len(projects) > 0 {
		// #nosec G202 -- only ? placeholders are joined in
		rows, err := s.db.R.QueryContext(ctx, `SELECT id, key, name FROM projects WHERE id IN (`+placeholders(len(projects))+`)`, int64Args(projects)...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var p SessionProject
			if err := rows.Scan(&p.ID, &p.Key, &p.Name); err != nil {
				rows.Close()
				return err
			}
			pnames[p.ID] = &p
		}
		rows.Close()
	}
	irefs := map[int64]*IssueRef{}
	if len(issues) > 0 {
		// #nosec G202 -- only ? placeholders are joined in
		rows, err := s.db.R.QueryContext(ctx, `SELECT i.id, p.key || '-' || i.number, i.title, i.type FROM issues i JOIN projects p ON p.id = i.project_id
			WHERE i.id IN (`+placeholders(len(issues))+`) AND `+draftsHidden(actor, "i"), int64Args(issues)...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var r IssueRef
			if err := rows.Scan(&r.ID, &r.Key, &r.Title, &r.Type); err != nil {
				rows.Close()
				return err
			}
			irefs[r.ID] = &r
		}
		rows.Close()
	}
	open := map[int64]int{}
	// #nosec G202 -- only ? placeholders are joined in
	rows, err := s.db.R.QueryContext(ctx, `SELECT session_id, count(*) FROM requests WHERE session_id IN (`+placeholders(len(ids))+`)
		AND state = 'open' AND (snoozed_until IS NULL OR snoozed_until <= ?) GROUP BY session_id`, append(int64Args(ids), s.nowMS())...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id int64
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			rows.Close()
			return err
		}
		open[id] = n
	}
	rows.Close()
	for _, x := range list {
		x.User = s.cachedUser(ctx, people, sql.NullInt64{Int64: x.userID, Valid: true})
		if x.projectID.Valid {
			x.Project = pnames[x.projectID.Int64]
		}
		if x.issueID.Valid {
			x.Issue = irefs[x.issueID.Int64]
		}
		x.OpenRequests = open[x.ID]
		if x.userID != actor.ID() && !actor.IsAdmin() {
			x.LastPrompt = ""
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := s.sessionReviews(ctx, actor, list); err != nil {
		return err
	}
	return s.followUpBriefs(ctx, actor, list)
}

// sessionVisible: the owner, admins, and members of the session's project.
func (s *Service) sessionVisible(ctx context.Context, q queryer, actor *Actor, x *AgentSession) bool {
	if actor == nil || actor.User == nil {
		return false
	}
	if (x.userID == actor.ID() && (actor.Scope == nil || (!x.projectID.Valid && actor.Session != 0 && x.ID == actor.Session))) || actor.IsAdmin() {
		return true
	}
	if !x.projectID.Valid {
		return false
	}
	r, rerr := s.projectRole(ctx, q, actor, x.projectID.Int64)
	if rerr != nil {
		if readFault(rerr) {
			s.log.WarnContext(ctx, "project role failed", "projectid", x.projectID.Int64, "err", rerr)
		}
	}
	return r > RoleNone
}

// AgentSessionQuery narrows a session list.
type AgentSessionQuery struct {
	User    string // a person (id, username or "me")
	Machine string
	Repo    string
	Branch  string
	Project string // a project key
	State   string // working, waiting, idle, ended; "active": all but ended
	Agent   string // an agent spec
	Limit   int
	Offset  int
}

// AgentSessionPage is a page of sessions, most recently seen first.
type AgentSessionPage struct {
	Sessions []*AgentSession `json:"sessions"`
	Total    int             `json:"total"`
	// Next, when set, is the offset of the following page.
	Next int `json:"next,omitempty"`
}

// ListAgentSessions lists the sessions the actor may see.
func (s *Service) ListAgentSessions(ctx context.Context, actor *Actor, q AgentSessionQuery) (*AgentSessionPage, error) {
	if actor == nil || actor.User == nil {
		return nil, ErrUnauthorized
	}
	if q.Limit <= 0 || q.Limit > 200 {
		q.Limit = 50
	}
	now := s.nowMS()
	idleCut, endCut := now-sessionIdleAfter.Milliseconds(), now-sessionEndedAfter.Milliseconds()
	stateExpr := `(CASE WHEN s.state = 'ended' OR s.last_seen_at <= ? THEN 'ended' WHEN s.last_seen_at <= ? THEN 'idle' ELSE s.state END)`
	where, args := []string{"1=1"}, []any{}
	if !actor.IsAdmin() {
		member, margs := actor.MemberProjects(RoleViewer)
		where = append(where, `((s.user_id = ? AND (? OR (s.project_id IS NULL AND s.id = ?))) OR s.project_id IN `+member+`)`)
		args = append(append(args, actor.ID(), actor.Scope == nil, actor.Session), margs...)
	}
	if q.User != "" {
		u, err := s.resolveUser(ctx, s.db.R, actor, q.User)
		if err != nil {
			return nil, err
		}
		where, args = append(where, "s.user_id = ?"), append(args, u.ID)
	}
	if q.Machine != "" {
		where, args = append(where, "s.machine = ? COLLATE NOCASE"), append(args, q.Machine)
	}
	if q.Repo != "" {
		where, args = append(where, "s.repo = ? COLLATE NOCASE"), append(args, q.Repo)
	}
	if q.Branch != "" {
		where, args = append(where, "s.branch = ?"), append(args, q.Branch)
	}
	if q.Project != "" {
		p, err := s.projectByRef(ctx, s.db.R, q.Project)
		if err != nil {
			return nil, err
		}
		if err := s.requireProjectRole(ctx, s.db.R, actor, p.ID, RoleViewer); err != nil {
			return nil, err
		}
		where, args = append(where, "s.project_id = ?"), append(args, p.ID)
	}
	switch q.State {
	case "":
	case "active":
		where, args = append(where, stateExpr+" != 'ended'"), append(args, endCut, idleCut)
	default:
		if !slices.Contains(SessionStates, q.State) {
			return nil, invalid("state must be one of %s, or active", strings.Join(SessionStates, ", "))
		}
		where, args = append(where, stateExpr+" = ?"), append(args, endCut, idleCut, q.State)
	}
	spec := strings.TrimSpace(q.Agent)
	cond := strings.Join(where, " AND ")
	order := ` ORDER BY s.last_seen_at DESC, s.id DESC`
	page := &AgentSessionPage{Sessions: []*AgentSession{}}
	scan := func(rows *sql.Rows) ([]*AgentSession, error) {
		defer rows.Close()
		var out []*AgentSession
		for rows.Next() {
			x, err := scanSession(rows, now)
			if err != nil {
				return nil, err
			}
			out = append(out, x)
		}
		return out, rows.Err()
	}
	if spec != "" {
		// #nosec G202 -- fixed fragments; values are bound
		rows, err := s.db.R.QueryContext(ctx, `SELECT `+sessionCols+` FROM agent_sessions s WHERE `+cond+order+` LIMIT 3000`, args...)
		if err != nil {
			return nil, err
		}
		all, err := scan(rows)
		if err != nil {
			return nil, err
		}
		all = slices.DeleteFunc(all, func(x *AgentSession) bool { return !AgentMatches(spec, x.Agent) && !AgentMatches(spec, x.Model) })
		page.Total = len(all)
		if q.Offset < len(all) {
			page.Sessions = all[q.Offset:min(len(all), q.Offset+q.Limit)]
		}
	} else {
		// #nosec G202 -- fixed fragments; values are bound
		if err := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM agent_sessions s WHERE `+cond, args...).Scan(&page.Total); err != nil {
			return nil, err
		}
		// #nosec G202 -- fixed fragments; values are bound
		rows, err := s.db.R.QueryContext(ctx, `SELECT `+sessionCols+` FROM agent_sessions s WHERE `+cond+order+` LIMIT ? OFFSET ?`, append(args, q.Limit, q.Offset)...)
		if err != nil {
			return nil, err
		}
		if page.Sessions, err = scan(rows); err != nil {
			return nil, err
		}
		if page.Sessions == nil {
			page.Sessions = []*AgentSession{}
		}
	}
	if q.Offset+len(page.Sessions) < page.Total {
		page.Next = q.Offset + len(page.Sessions)
	}
	return page, s.sessionMeta(ctx, actor, page.Sessions)
}

// sessionByID loads a session the actor may see.
func (s *Service) sessionByID(ctx context.Context, q queryer, actor *Actor, id int64) (*AgentSession, error) {
	x, err := scanSession(q.QueryRowContext(ctx, `SELECT `+sessionCols+` FROM agent_sessions s WHERE s.id = ?`, id), s.nowMS())
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notFound("session")
	}
	if err != nil {
		return nil, err
	}
	if !s.sessionVisible(ctx, q, actor, x) {
		return nil, notFound("session")
	}
	return x, nil
}

// CurrentAgentSession is one of the actor's own sessions, found the way the
// CLI knows it: by its session id (cliID) and, if given, the machine. With no
// cliID, the session the request's X-Waypoint-Session header named. `wp
// followup` uses it to act on "this session" (WP-D22).
func (s *Service) CurrentAgentSession(ctx context.Context, actor *Actor, cliID, machine string) (*AgentSession, error) {
	if actor == nil || actor.User == nil || actor.User.ID == 0 {
		return nil, ErrUnauthorized
	}
	id := actor.Session
	if cliID != "" {
		id = s.SessionForHeader(ctx, actor.ID(), cliID, machine)
	}
	if id == 0 {
		return nil, notFound("session")
	}
	x, err := s.sessionByID(ctx, s.db.R, actor, id)
	if err != nil {
		return nil, err
	}
	if err := s.sessionMeta(ctx, actor, []*AgentSession{x}); err != nil {
		return nil, err
	}
	return x, nil
}

// SessionItem is a record a session touched.
type SessionItem struct {
	Kind   string    `json:"kind"`
	Label  string    `json:"label"` // WP-12, a page title, R-4
	Detail string    `json:"detail,omitempty"`
	URL    string    `json:"url,omitempty"`
	At     time.Time `json:"at"`
	Data   any       `json:"data,omitempty"`
}

// TimelineEntry is one line of a session's timeline.
type TimelineEntry struct {
	ID     int64     `json:"id"`
	Kind   string    `json:"kind"`
	Label  string    `json:"label,omitempty"`
	Detail string    `json:"detail,omitempty"`
	Text   string    `json:"text,omitempty"` // a prompt longer than its detail, whole (WP-860)
	URL    string    `json:"url,omitempty"`
	At     time.Time `json:"at"`
}

const sessionEventsKept = 1500

// PromptWithheldLine is the timeline line of a prompt whose text was not sent.
const PromptWithheldLine = "(prompt text not recorded: wp hook --no-prompts)"

const (
	sessionPromptLine = 300
	sessionPromptMax  = 32 << 10
)

// AgentSessionSummary is what a session did, as WP-D16 describes it: what it is
// doing, what it finished, what it put off, and what waits on a person.
type AgentSessionSummary struct {
	Session *AgentSession `json:"session"`
	Doing   struct {
		Title      string    `json:"title,omitempty"`
		Task       *IssueRef `json:"task,omitempty"`
		LastPrompt string    `json:"last_prompt,omitempty"`
		LastUpdate string    `json:"last_update,omitempty"`
	} `json:"doing"`
	Done struct {
		IssuesClosed  []SessionItem `json:"issues_closed"`
		IssuesCreated []SessionItem `json:"issues_created"`
		Comments      int           `json:"comments"`
		Pages         []SessionItem `json:"pages"`
		PullRequests  []SessionItem `json:"pull_requests"`
		Commits       []SessionItem `json:"commits"`
	} `json:"done"`
	// Deferred: issues it filed into the backlog or To Do, and requests
	// that were snoozed.
	Deferred struct {
		Issues   []SessionItem `json:"issues"`
		Requests []*Request    `json:"requests"`
	} `json:"deferred"`
	Waiting  []*Request      `json:"waiting"` // its open requests
	Requests []*Request      `json:"requests"`
	Runs     []SessionRun    `json:"runs"`
	Timeline []TimelineEntry `json:"timeline"`
}

// SessionRun is time an agent held an issue in this session.
type SessionRun struct {
	Issue        string     `json:"issue"`
	Title        string     `json:"title"`
	StartedAt    time.Time  `json:"started_at"`
	EndedAt      *time.Time `json:"ended_at,omitempty"`
	Outcome      string     `json:"outcome,omitempty"`
	InputTokens  int64      `json:"input_tokens"`
	OutputTokens int64      `json:"output_tokens"`
}

// GetSession returns a session with its summary.
func (s *Service) GetAgentSession(ctx context.Context, actor *Actor, id int64) (*AgentSessionSummary, error) {
	x, err := s.sessionByID(ctx, s.db.R, actor, id)
	if err != nil {
		return nil, err
	}
	if err := s.sessionMeta(ctx, actor, []*AgentSession{x}); err != nil {
		return nil, err
	}
	sum := &AgentSessionSummary{Session: x}
	sum.Doing.Title, sum.Doing.Task, sum.Doing.LastPrompt, sum.Doing.LastUpdate = x.Title, x.Issue, x.LastPrompt, x.LastUpdate
	sum.Done.IssuesClosed, sum.Done.IssuesCreated, sum.Done.Pages = []SessionItem{}, []SessionItem{}, []SessionItem{}
	sum.Done.PullRequests, sum.Done.Commits, sum.Deferred.Issues = []SessionItem{}, []SessionItem{}, []SessionItem{}
	sum.Deferred.Requests, sum.Waiting, sum.Requests, sum.Runs, sum.Timeline = []*Request{}, []*Request{}, []*Request{}, []SessionRun{}, []TimelineEntry{}

	ownPrompts := x.userID == actor.ID() || actor.IsAdmin()
	refusedText := ownPrompts
	if !refusedText && x.projectID.Valid {
		role, rerr := s.projectRole(ctx, s.db.R, actor, x.projectID.Int64)
		if rerr != nil {
			if readFault(rerr) {
				s.log.WarnContext(ctx, "project role failed", "projectid", x.projectID.Int64, "err", rerr)
			}
		}
		refusedText = role >= RoleEditor
	}
	refusedText = refusedText && !actor.HidesCommandText()
	rows, err := s.db.R.QueryContext(ctx, `SELECT id, kind, ref_type, label, url, detail, data, created_at FROM session_events WHERE session_id = ? AND kind != ? ORDER BY id DESC LIMIT 1000`, id, outstandingKind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	events := []TimelineEntry{}
	for rows.Next() {
		var e TimelineEntry
		var refType, data string
		var at int64
		if err := rows.Scan(&e.ID, &e.Kind, &refType, &e.Label, &e.URL, &e.Detail, &data, &at); err != nil {
			return nil, err
		}
		e.At = msTime(at)
		if (e.Kind == "prompt" && !ownPrompts) || (e.Kind == "refused" && !refusedText) {
			e.Detail = ""
		} else if e.Kind == "prompt" && data != "{}" {
			var d struct {
				Text string `json:"text"`
			}
			_ = json.Unmarshal([]byte(data), &d)
			e.Text = d.Text
		}
		events = append(events, e)
		item := SessionItem{Kind: e.Kind, Label: e.Label, Detail: e.Detail, URL: e.URL, At: e.At}
		switch e.Kind {
		case "issue_closed":
			sum.Done.IssuesClosed = append(sum.Done.IssuesClosed, item)
		case "issue_created":
			sum.Done.IssuesCreated = append(sum.Done.IssuesCreated, item)
			var d struct {
				Category string `json:"category"`
			}
			_ = json.Unmarshal([]byte(data), &d)
			if d.Category == CatBacklog || d.Category == CatTodo {
				sum.Deferred.Issues = append(sum.Deferred.Issues, item)
			}
		case "comment":
			sum.Done.Comments++
		case "page", "design", "glossary":
			sum.Done.Pages = append(sum.Done.Pages, item)
		case "pr_linked":
			sum.Done.PullRequests = append(sum.Done.PullRequests, item)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sum.Timeline = events
	reqs, err := s.sessionRequests(ctx, actor, id)
	if err != nil {
		return nil, err
	}
	now := s.nowMS()
	for _, r := range reqs {
		sum.Requests = append(sum.Requests, r)
		switch {
		case r.State == RequestOpen && r.snoozed(now):
			sum.Deferred.Requests = append(sum.Deferred.Requests, r)
		case r.State == RequestOpen:
			sum.Waiting = append(sum.Waiting, r)
		}
		if r.Result.Commit != "" {
			sum.Done.Commits = append(sum.Done.Commits, SessionItem{Kind: "commit", Label: shortSHA(r.Result.Commit), Detail: r.Title, URL: r.URL, At: r.UpdatedAt})
		}
		if r.Result.PRURL != "" {
			sum.Done.PullRequests = append(sum.Done.PullRequests, SessionItem{Kind: "pr", Label: r.Result.PRTitle, Detail: r.Title, URL: r.Result.PRURL, At: r.UpdatedAt})
		}
	}
	rr, err := s.db.R.QueryContext(ctx, `SELECT p.key || '-' || i.number, i.title, r.started_at, r.ended_at, r.outcome, r.input_tokens, r.output_tokens
		FROM agent_runs r JOIN issues i ON i.id = r.issue_id JOIN projects p ON p.id = i.project_id WHERE r.session_id = ? ORDER BY r.id DESC LIMIT 50`, id)
	if err != nil {
		return nil, err
	}
	defer rr.Close()
	for rr.Next() {
		var run SessionRun
		var started int64
		var ended sql.NullInt64
		if err := rr.Scan(&run.Issue, &run.Title, &started, &ended, &run.Outcome, &run.InputTokens, &run.OutputTokens); err != nil {
			return nil, err
		}
		run.StartedAt, run.EndedAt = msTime(started), ptrTime(ended)
		sum.Runs = append(sum.Runs, run)
	}
	return sum, rr.Err()
}

func shortSHA(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}

// SessionHook applies a batch of hook events from an agent's CLI, in order.
// The last event decides what comes back: at Stop (unless it is a Stop that
// already continued) and SessionStart, the decisions that arrived since the
// agent asked. It is one transaction: a hook is one HTTP call.
func (s *Service) SessionHook(ctx context.Context, actor *Actor, evs []HookEvent) (*HookResult, error) {
	if actor == nil || actor.User == nil || actor.User.ID == 0 {
		return nil, ErrUnauthorized
	}
	if len(evs) == 0 {
		return nil, invalid("no events")
	}
	if len(evs) > 200 {
		return nil, invalid("at most 200 events at once")
	}
	for _, ev := range evs {
		if strings.TrimSpace(ev.SessionID) == "" || len(ev.SessionID) > 200 {
			return nil, invalid("session_id is required")
		}
		if len(ev.Machine) > 200 || len(ev.Cwd) > 4096 {
			return nil, invalid("machine or cwd too long")
		}
	}
	evs = append([]HookEvent(nil), evs...)
	for n := range evs {
		if evs[n].Event == "UserPromptSubmit" {
			evs[n].Prompt = UnwrapPasted(evs[n].Prompt)
		}
	}
	res := &HookResult{}
	lastQuiet := false
	var perr error
	if res.Pause, perr = s.sessionPause(ctx, actor.ID(), pausedAgent(actor)); perr != nil {
		return nil, perr
	}
	res.Guard = s.guardState(ctx, actor.ID())
	pausedStop := res.Pause != nil && evs[len(evs)-1].Event == "Stop"
	var advance *stepRow
	var review *reviewAsk
	leftStop := false
	err := s.write(ctx, actor, func(t *tx) error {
		for n, ev := range evs {
			var prevModel string
			_ = t.QueryRowContext(ctx, `SELECT model FROM agent_sessions WHERE user_id = ? AND machine = ? AND cli_id = ?`,
				actor.ID(), strings.TrimSpace(ev.Machine), strings.TrimSpace(ev.SessionID)).Scan(&prevModel)
			x, created, err := s.touchSession(ctx, t, actor, &ev)
			if err != nil {
				return err
			}
			res.Session = x.ID
			if err := s.recordObserved(ctx, t, actor, x, &ev); err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					return err
				}
				s.log.WarnContext(ctx, "record observed", "session", x.ID, "event", ev.Event, "err", err)
				if err := s.addDrop(ctx, t, actor, cmp(strings.TrimSpace(ev.Machine), "unknown"), "server_error", ev.Event, 1, s.hookTime(&ev)); err != nil {
					return err
				}
			}
			// Model Watch: detect model downgrades (PostModelSwitch, silent
			// requested-vs-served mismatch, or weaker ev.Model vs prior model)
			// and live transcript safety signals (WP-2694). Ignore subagent
			// events (ev.AgentID != "") so spawning a Haiku/Sonnet subagent
			// never falsely triggers a tier_drop downgrade on its Opus parent.
			// Recompute per event so a later recovery in a multi-event outbox
			// batch can clear an earlier stop while a stale pre-downgrade event
			// cannot clear a newer stop.
			res.DowngradeStop = nil
			res.DowngradeStopUnknown = false
			const maxHookSafetySignals = 32
			if len(ev.SafetySignals) > maxHookSafetySignals {
				ev.SafetySignals = ev.SafetySignals[len(ev.SafetySignals)-maxHookSafetySignals:]
			}
			if len(ev.RecentCommands) > maxHookSafetySignals {
				ev.RecentCommands = ev.RecentCommands[len(ev.RecentCommands)-maxHookSafetySignals:]
			}
			evAt := s.hookTime(&ev)
			if strings.TrimSpace(ev.AgentID) == "" {
				fromM := cmp(strings.TrimSpace(ev.FromModel), strings.TrimSpace(prevModel))
				toM := cmp(strings.TrimSpace(ev.ActiveModel), strings.TrimSpace(ev.Model))
				// UserPromptSubmit fires before the next API call (so transcript
				// fallback may still reflect the previous turn); only evaluate a
				// downgrade when an actual switch/response occurred (PostModelSwitch,
				// Stop, SessionStart, or explicit FromModel/RequestedModel).
				shouldCheckDowngrade := ev.Event != "UserPromptSubmit" || strings.TrimSpace(ev.FromModel) != "" || strings.TrimSpace(ev.RequestedModel) != ""
				if shouldCheckDowngrade && toM != "" && (fromM != "" || strings.TrimSpace(ev.RequestedModel) != "") {
					if dir, derr := s.checkModelDowngradeTx(ctx, t, actor, x, fromM, toM, strings.TrimSpace(ev.RequestedModel), evAt); derr != nil {
						s.log.WarnContext(ctx, "model watch: check downgrade", "session", x.ID, "err", derr)
					} else if dir != nil {
						res.DowngradeStop = dir
					}
				}
				if len(ev.SafetySignals) > 0 {
					if dir, serr := s.recordHookSafetySignalsTx(ctx, t, actor, x, &ev, evAt); serr != nil {
						s.log.WarnContext(ctx, "model watch: record hook safety signals", "session", x.ID, "err", serr)
					} else if dir != nil {
						res.DowngradeStop = dir
					}
				}
				if res.DowngradeStop == nil && s.modelWatch != nil {
					if activeDir, derr := s.modelWatch.ActiveDowngradeStop(ctx, t, x.ID); derr != nil {
						s.log.WarnContext(ctx, "model watch: check active downgrade stop", "session", x.ID, "err", derr)
						res.DowngradeStopUnknown = true
					} else if activeDir != nil {
						// Only clear an active downgrade stop when a recovery event
						// (SessionStart, PostModelSwitch, or UserPromptSubmit)
						// occurred at or after the stop was recorded — never on a
						// delayed pre-downgrade event drained from the CLI outbox!
						if toM != "" && activeDir.FromModel != "" && !modelwatch.AssessDowngrade(activeDir.FromModel, toM, "").IsDowngrade &&
							(ev.Event == "SessionStart" || ev.Event == "PostModelSwitch" || ev.Event == "UserPromptSubmit") &&
							evAt >= activeDir.StoppedAt {
							if cerr := s.modelWatch.ClearSessionDowngradeStopsTx(ctx, t, x.ID); cerr != nil {
								s.log.WarnContext(ctx, "model watch: clear recovered downgrade stop", "session", x.ID, "err", cerr)
							}
						} else {
							res.DowngradeStop = activeDir
						}
					}
				}
			} else if s.modelWatch != nil {
				// Subagents still honor an existing active stop on their parent session.
				if activeDir, derr := s.modelWatch.ActiveDowngradeStop(ctx, t, x.ID); derr != nil {
					s.log.WarnContext(ctx, "model watch: check active parent downgrade stop", "session", x.ID, "err", derr)
					res.DowngradeStopUnknown = true
				} else if activeDir != nil {
					res.DowngradeStop = activeDir
				}
			}
			if created {
				var extra map[string]any
				if job := s.linkSpawned(ctx, t, actor, x, &ev); job != 0 {
					extra = map[string]any{"job": job}
				}
				t.emit(sessionEvent(EvSessionStarted, x, extra))
			}
			if err := s.applyHookEvent(ctx, t, actor, x, &ev); err != nil {
				return err
			}
			last := n == len(evs)-1
			if last && (ev.Event == "SessionStart" || ev.Event == "SubagentStart") {
				text, err := s.deliverInstructions(ctx, t, x, &ev)
				if err != nil {
					if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
						return err
					}
					s.log.WarnContext(ctx, "agent instructions", "session", x.ID, "event", ev.Event, "err", err)
				}
				res.Instructions = text
			}
			if last && ev.kept != "" {
				res.Block, advance, review = ev.kept, ev.advance, ev.review
				continue
			}
			if last {
				lastQuiet = ev.quiet
			}
			if last && ev.quiet && ev.Event != "Stop" {
				continue
			}
			if last && ev.Event == "Stop" {
				leftStop = sessionLeftAlone(ctx, t, x.ID)
			}
			held := pausedStop || leftStop || ev.GuardStopped || res.DowngradeStop != nil
			hookRoom := 0
			startFull := false // SessionStart's context room is used up: leave them queued
			switch ev.Event {
			case "SessionStart":
				// The instructions go out ahead of the decisions in the
				// same context, so they come out of its room.
				hookRoom = sessionStartDecisionRoom - len(res.Instructions) - 2
				if hookRoom <= 0 {
					startFull = true
				}
			case "UserPromptSubmit":
				hookRoom = bundleRoom
			}
			if last && (ev.Event == "SessionStart" || (ev.Event == "UserPromptSubmit" && res.DowngradeStop == nil) || (ev.Event == "Stop" && !ev.StopHookActive && !held)) {
				if !startFull {
					res.Deliver, err = s.takeDecisions(ctx, t, actor, x, ev.Event == "SessionStart", ev.Event != "Stop", hookRoom)
					if err != nil {
						return err
					}
				}
			}
			if last && (ev.Event == "SessionStart" || (ev.Event == "UserPromptSubmit" && res.DowngradeStop == nil) || (ev.Event == "Stop" && !held)) {
				via := "stop"
				switch ev.Event {
				case "SessionStart":
					via = "start"
				case "UserPromptSubmit":
					via = "prompt"
				}
				msgRoom := -1
				if startFull {
					msgRoom = 0
				} else if hookRoom > 0 {
					msgRoom = hookRoom - len(DecisionsText(res.Deliver))
					if len(res.Deliver) > 0 {
						msgRoom -= 2
					}
					if msgRoom < 0 {
						msgRoom = 0
					}
				}
				if res.Messages, err = s.takeMessages(ctx, t, x, via, res.Pause != nil, len(res.Deliver) > 0, msgRoom); err != nil {
					return err
				}
			}
			// If a Stop is already continuing the agent (for a waking decision
			// or message), bundle any remaining non-waking decided requests
			// into this same turn so they don't linger (WP-1869).
			if last && ev.Event == "Stop" && !ev.StopHookActive && !held && (len(res.Deliver) > 0 || len(res.Messages) > 0) {
				extra, err := s.takeDecisions(ctx, t, actor, x, false, true, 0)
				if err != nil {
					return err
				}
				res.Deliver = append(res.Deliver, extra...)
			}
			if last && ev.Event == "Stop" {
				if delivered := len(res.Deliver) > 0 || len(res.Messages) > 0; delivered || !ev.quiet {
					if err := s.settleStop(ctx, t, x, &ev, delivered); err != nil {
						return err
					}
				}
				if !ev.StopHookActive && len(res.Deliver) == 0 && len(res.Messages) == 0 {
					if done, err := s.taskSessionDone(ctx, t, x.ID); err != nil {
						s.log.WarnContext(ctx, "task session done", "session", x.ID, "err", err)
					} else {
						res.End = done
					}
				}
				if !ev.StopHookActive && !ev.quiet && len(res.Deliver) == 0 && len(res.Messages) == 0 && len(runningTasks(ev.Pending)) == 0 {
					if note, err := s.bigSessionNote(ctx, t, x.ID); err != nil {
						s.log.WarnContext(ctx, "big session note", "session", x.ID, "err", err)
					} else {
						res.Note = note
					}
				}
				switch {
				case pausedStop:
					res.Note = pausedStopNote(res.Pause)
				case leftStop:
					if err := s.stopStep(ctx, t, x.ID, "left", "you stopped Waypoint in the session"); err != nil {
						s.log.WarnContext(ctx, "stop step", "session", x.ID, "err", err)
					}
				case !ev.StopHookActive && !ev.quiet && !ev.GuardStopped && res.DowngradeStop == nil && len(res.Deliver) == 0 && len(res.Messages) == 0:
					//wplint:ignore writeclosure agentWork can queue a background safety screen of a candidate task; it screens the task, not this Stop, and records only its own result
					if note, err := s.autopilotAtStop(ctx, t, x, &ev); err != nil {
						s.log.WarnContext(ctx, "autopilot at stop", "session", x.ID, "err", err)
					} else if note != "" {
						res.Note = note
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if review != nil {
		res.Block = s.reviewProgress(ctx, review)
	}
	if advance != nil {
		st := advance
		s.goBG(func() {
			if err := s.advanceStep(context.WithoutCancel(ctx), st); err != nil {
				if readFault(err) && !missingOrDenied(err) {
					s.log.WarnContext(ctx, "advance step failed", "session", st.sessionID, "err", err)
				}
			}
		})
	}
	res.Text = joinText(DecisionsText(res.Deliver), MessagesText(res.Messages))
	if evs[len(evs)-1].Event == "SessionStart" && !lastQuiet {
		res.Text = joinText(res.Text, s.autopilotSessionNote(ctx, res.Session, 0))
	}
	if last := evs[len(evs)-1]; last.Event == "Stop" && !last.StopHookActive && !lastQuiet && !pausedStop && !leftStop && !last.GuardStopped && res.Text == "" && res.Session != 0 {
		// A running subagent wakes the session when it reports, and the findings
		// usually wait on its work: asking costs a turn that answers "not yet".
		if running := allRunningTasks(last.Pending); len(running) > 0 && !pendingSubagent(last.Pending) && !s.followUpTalks(ctx, res.Session) {
			ac := *actor
			ac.Session = res.Session
			if o, err := s.SessionOutstanding(ctx, &ac, OutstandingAtStop); err != nil {
				s.log.WarnContext(ctx, "outstanding work at stop", "session", res.Session, "err", err)
			} else {
				res.Text = o.stopText(running)
			}
		}
	}
	if last := evs[len(evs)-1]; (last.Event == "SessionStart" || last.Event == "UserPromptSubmit") && last.Repo != "" {
		res.EnvHosts = s.EnvGuardHosts(ctx, actor, last.Repo)
	}
	if last := evs[len(evs)-1]; last.Event == "Stop" && !lastQuiet && !pausedStop && !leftStop && !last.GuardStopped && res.Text == "" && s.followUpTalks(ctx, res.Session) {
		res.Await = int(stopAwait / time.Second)
		s.expectAwait(res.Session)
	}
	if last := evs[len(evs)-1]; (last.Event == "SessionStart" || last.Event == "UserPromptSubmit" || last.Event == "Stop") && res.Session != 0 && res.Pause == nil && !leftStop {
		if left, err := sessionLeftAloneErr(ctx, s.db.R, res.Session); err == nil && !left {
			res.BundlePending = s.sessionHasDeliverableBundle(ctx, actor, res.Session)
		}
	}
	if res.Text != "" || res.Await > 0 {
		res.End = false
	}
	for _, ev := range evs {
		if ev.Event == "Stop" || ev.Event == "SessionEnd" || ev.Event == "SessionStart" || ev.Event == "UserPromptSubmit" {
			s.invalidateSessionCache(actor.ID(), ev.Machine, ev.SessionID)
		}
	}
	s.publishSession(ctx, res.Session)
	return res, nil
}

// joinText joins the non-empty parts of what an agent is told.
func joinText(parts ...string) string {
	var keep []string
	for _, p := range parts {
		if p != "" {
			keep = append(keep, p)
		}
	}
	return strings.Join(keep, "\n\n")
}

// sessionEvent builds the event for a session, scoped so only people who
// may see it receive it.
func sessionEvent(kind string, x *AgentSession, extra map[string]any) *Event {
	d := map[string]any{"session": x.ID, "machine": x.Machine, "repo": x.Repo, "branch": x.Branch, "agent": x.Agent}
	for k, v := range extra {
		d[k] = v
	}
	e := &Event{Kind: kind, Data: d}
	if x.projectID.Valid {
		e.ProjectID = x.projectID.Int64
	} else {
		e.UserID = x.userID
	}
	return e
}

// publishSession tells live clients a session changed, and the automation
// runs waiting for it to (WP-D18: "still waiting after 15 minutes" waits for
// the session to be updated into another state). Automations are not
// triggered by it: session.waiting and the others carry that.
func (s *Service) publishSession(ctx context.Context, id int64) {
	var user int64
	var project sql.NullInt64
	var state string
	if err := s.db.R.QueryRowContext(ctx, `SELECT user_id, project_id, state FROM agent_sessions WHERE id = ?`, id).Scan(&user, &project, &state); err != nil {
		return
	}
	data := map[string]any{"session": id, "state": state}
	s.Hub.Publish(&Event{Kind: EvSessionUpdated, UserID: user, Data: data})
	if project.Valid {
		s.Hub.Publish(&Event{Kind: EvSessionUpdated, ProjectID: project.Int64, Data: data})
	}
	e := &Event{Kind: EvSessionUpdated, ProjectID: project.Int64, At: s.now().UTC(), Data: data}
	s.matchWaits(context.WithoutCancel(ctx), e)
}

// hookTime is when an event happened: its own time if the CLI queued it,
// within reason, else now.
func (s *Service) hookTime(ev *HookEvent) int64 {
	now := s.nowMS()
	if ev.At > 0 && ev.At <= now+60_000 && ev.At > now-sessionEndedAfter.Milliseconds()*7 {
		return ev.At
	}
	return now
}

// CountUnregisteredWrite counts a write that named, in X-Waypoint-Session, a
// session the server has not registered (yet): the row it makes gets no
// session, and nothing retries it (WP-1470). The hook's own calls, which
// register sessions, are not counted by the caller.
func (s *Service) CountUnregisteredWrite(ctx context.Context, userID int64, machine string) {
	if userID == 0 {
		return
	}
	err := s.write(ctx, SystemActor(), func(t *tx) error {
		return addDropRow(ctx, t, userID, cmp(machine, "unknown"), DropUnregisteredWrite, "api", 1, s.nowMS())
	})
	if err != nil {
		s.log.WarnContext(ctx, "count unregistered session write", "err", err)
	}
}

// agentLabel is the one place that decides the agent a session, and the
// pauses that match it, are labelled with (WP-1470): the identity the request
// carries (an agent token's own, else the CLI's X-Waypoint-Agent header),
// the same one events record as "via"; only when it says none, the agent the
// hook's own cli names. A cli that names none is "claude" (as before), which
// is anthropic/claude-code, so with no identity and no cli that is still the
// answer: pausedAgent has no cli to pass (pauses are matched from the actor
// alone), so a pause for a session of another CLI with no identity is matched
// as Claude Code. A Gemini or Antigravity session that names its CLI is not
// recorded as Claude Code.
func agentLabel(actor *Actor, cli string) string {
	if a := actor.AgentName(); a != "" {
		return a
	}
	name := strings.ToLower(cmp(strings.TrimSpace(cli), "claude"))
	return cmp(harness.AgentForCLI(name), name)
}

// cleanSpawnedBy validates a session's spawned_by claim. For scout:<parent>,
// it requires a non-empty distinct parent session belonging to actor on the
// same machine so a caller cannot forge cross-user or self parent claims.
func (s *Service) cleanSpawnedBy(ctx context.Context, q queryer, actor *Actor, machine, sessionID, raw string) (string, error) {
	sp := strings.TrimSpace(raw)
	if sp == "" || len(sp) > 220 {
		return "", nil
	}
	parent, isScout := strings.CutPrefix(sp, ScoutSpawnedByPrefix)
	if !isScout {
		return sp, nil
	}
	parent = strings.TrimSpace(parent)
	if parent == "" || parent == strings.TrimSpace(sessionID) {
		return "", nil
	}
	var exists int
	err := q.QueryRowContext(ctx, `SELECT 1 FROM agent_sessions WHERE user_id = ? AND machine = ? AND cli_id = ?`,
		actor.ID(), machine, parent).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return ScoutSpawnedByPrefix + parent, nil
}

// touchSession registers the session (or updates its place and last-seen
// time) for a hook event.
func (s *Service) touchSession(ctx context.Context, t *tx, actor *Actor, ev *HookEvent) (*AgentSession, bool, error) {
	at := s.hookTime(ev)
	machine := cmp(strings.TrimSpace(ev.Machine), "unknown")
	sp, err := s.cleanSpawnedBy(ctx, t, actor, machine, ev.SessionID, ev.SpawnedBy)
	if err != nil {
		return nil, false, err
	}
	x, err := scanSession(t.QueryRowContext(ctx, `SELECT `+sessionCols+` FROM agent_sessions s WHERE s.user_id = ? AND s.machine = ? AND s.cli_id = ?`,
		actor.ID(), machine, ev.SessionID), at)
	created := false
	if errors.Is(err, sql.ErrNoRows) {
		created = true
		kind, keys := SessionYours, ""
		if tasks := splitTaskKeys(ev.Task); len(tasks) > 0 {
			kind, keys = SessionTask, strings.Join(tasks, ",")
		}
		initT3 := cleanT3ThreadID(ev.T3ThreadID)
		initPane := cleanTmuxPane(ev.TmuxPane)
		if initT3 != "" {
			initPane = ""
		}
		res, err := t.ExecContext(ctx, `INSERT INTO agent_sessions(user_id, machine, cli_id, cli, agent, started_at, last_seen_at, kind, task_keys, started_server, started_wp, spawned_by, t3_thread_id, tmux_pane)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			actor.ID(), machine, ev.SessionID, cmp(ev.CLI, "claude"), agentLabel(actor, ev.CLI), at, at, kind, keys, s.cfg.Version, actor.ClientVersion, sp, initT3, initPane)
		if err != nil {
			return nil, false, err
		}
		id, _ := res.LastInsertId()
		if x, err = scanSession(t.QueryRowContext(ctx, `SELECT `+sessionCols+` FROM agent_sessions s WHERE s.id = ?`, id), at); err != nil {
			return nil, false, err
		}
	} else if err != nil {
		return nil, false, err
	}
	// runner_job follows whoever runs the session now: a person who resumes a
	// job's session takes it over.
	sets, args := seenSets(at)
	sets, args = append(sets, "runner_job = nullif(?, 0)"), append(args, actor.RunnerJob)
	if sp != "" {
		sets, args = append(sets, "spawned_by = CASE WHEN spawned_by = '' THEN ? ELSE spawned_by END"), append(args, sp)
	}
	tid := cleanT3ThreadID(ev.T3ThreadID)
	pane := cleanTmuxPane(ev.TmuxPane)
	if tid != "" {
		pane = ""
	}
	if ev.Event == "SessionStart" {
		// SessionStart is authoritative when a session starts or resumes in a
		// new host (T3 thread vs standalone tmux): switch cleanly and clear
		// the stale target so delivery never routes to an old host (WP-2361).
		if tid != "" {
			if tid != x.T3ThreadID {
				sets, args = append(sets, "t3_thread_id = ?"), append(args, tid)
				x.T3ThreadID = tid
			}
			if x.TmuxPane != "" {
				sets = append(sets, "tmux_pane = ''")
				x.TmuxPane = ""
			}
		} else if pane != "" {
			if pane != x.TmuxPane {
				sets, args = append(sets, "tmux_pane = ?"), append(args, pane)
				x.TmuxPane = pane
			}
			if x.T3ThreadID != "" {
				sets = append(sets, "t3_thread_id = ''")
				x.T3ThreadID = ""
			}
		} else if !created && at >= x.LastSeenAt.UnixMilli() && (x.T3ThreadID != "" || x.TmuxPane != "") {
			// Started or resumed outside T3 and tmux: no host to push to any
			// more. An older SessionStart replayed late from an outbox says
			// nothing about where the session runs now, so it clears nothing.
			sets = append(sets, "t3_thread_id = ''", "tmux_pane = ''")
			x.T3ThreadID, x.TmuxPane = "", ""
		}
	} else {
		if tid != "" && x.T3ThreadID == "" {
			sets, args = append(sets, "t3_thread_id = ?"), append(args, tid)
			x.T3ThreadID = tid
			if x.TmuxPane != "" {
				sets = append(sets, "tmux_pane = ''")
				x.TmuxPane = ""
			}
		} else if pane != "" && x.TmuxPane == "" && x.T3ThreadID == "" {
			sets, args = append(sets, "tmux_pane = ?"), append(args, pane)
			x.TmuxPane = pane
		}
	}
	if ev.Cwd != "" && ev.Cwd != x.Cwd {
		sets, args = append(sets, "cwd = ?"), append(args, ev.Cwd)
		x.Cwd = ev.Cwd
	}
	if ev.Repo != "" && !strings.EqualFold(ev.Repo, x.Repo) || (ev.Repo != "" && !x.projectID.Valid) {
		sets, args = append(sets, "repo = ?"), append(args, ev.Repo)
		x.Repo = ev.Repo
		var pid sql.NullInt64
		if p := s.projectForRepo(ctx, t, actor, ev.Repo); p != 0 {
			pid = sql.NullInt64{Int64: p, Valid: true}
		}
		sets, args = append(sets, "project_id = ?"), append(args, nullInt(ptrInt(pid)))
		x.projectID = pid
	}
	if ev.Branch != "" && ev.Branch != x.Branch {
		sets, args = append(sets, "branch = ?"), append(args, ev.Branch)
		x.Branch = ev.Branch
	}
	if ev.Cwd != "" || ev.Repo != "" {
		sets, args = append(sets, "worktree = ?"), append(args, boolInt(ev.Worktree))
		x.Worktree = ev.Worktree
	}
	// The root goes with the repository: both come only with the git facts
	// some events carry (WP-2279).
	if ev.Repo != "" {
		root, ok := cleanDir(ev.Root)
		if !ok {
			root = ""
		}
		sets, args = append(sets, "root = ?"), append(args, root)
	}
	// Only a brand-new session's SessionStart, a non-stale Claude resume
	// SessionStart (claude --resume --model), a downgrade to a weaker model,
	// PostModelSwitch, or the first model observed on an active session whose
	// SessionStart omitted model or reported "auto" (including T3 Code's
	// Claude Agent SDK sessions and non-Claude harnesses) may update
	// agent_sessions.model (WP-2036, WP-2228, WP-2335, WP-2694). Non-stale
	// Claude PostModelSwitch and SessionStart(resume) update agent_sessions.model
	// to reflect the current active model without raising audit-rejection rank
	// (rejecterModel always uses the weakest model in session_observed).
	// On a non-Claude harness a Stop without a model ends that chance
	// (model_unknown); a Claude session is never locked, so its next active hook
	// or header may still fill it. EnsureCLISessionWithModel and
	// ObserveSessionHeaderModel hold header models to the downgrade-only rule.
	//
	// Only Claude Code sends PostModelSwitch, so on another harness it is a
	// bare claim (bareSwitch), held to the rule CLI headers follow: the first
	// model unless the session stopped without one, after that only a
	// downgrade.
	// Prefer ActiveModel (the current turn's active main-thread model) over
	// ev.Model (which may carry WP-2228's full-transcript weakest-model fallback)
	// so post-recovery Stop/PermissionDenied hooks do not regress x.Model back to
	// a pre-recovery downgrade while recordObserved still retains the weaker
	// historical model in session_observed for WP-2228 anti-spoofing (WP-2694).
	if evModel := cmp(strings.TrimSpace(ev.ActiveModel), strings.TrimSpace(ev.Model)); strings.TrimSpace(ev.AgentID) == "" && evModel != "" && !strings.EqualFold(evModel, "auto") && len(evModel) <= 100 && evModel != x.Model {
		allowModel := false
		nonClaude := x.CLI != "" && x.CLI != "claude"
		bareSwitch := ev.Event == "PostModelSwitch" && nonClaude
		claim := ev.Event == "SessionStart" || ev.Event == "UserPromptSubmit" || ev.Event == "Stop" || bareSwitch
		switch {
		case ev.Event == "PostModelSwitch" && !nonClaude:
			// Claude Code's own /model switch: always the session's model now,
			// unless replayed late from an outbox (at < x.LastSeenAt).
			// It can't raise the session's rank: rejecterModel takes the
			// weakest model observed, the one switched from included
			// (recordObserved).
			allowModel = created || at >= x.LastSeenAt.UnixMilli()
		case ev.Event == "SessionStart" && (created || (!nonClaude && ev.Source == "resume" && at >= x.LastSeenAt.UnixMilli())):
			allowModel = true
		case claim && x.Model != "" &&
			weakerRejecter(resolveStrengthAtQ(ctx, t, strength.Parse(evModel, ""), at), resolveStrengthAtQ(ctx, t, strength.Parse(x.Model, ""), x.StartedAt.UnixMilli())):
			allowModel = true
		case x.Model == "" && (bareSwitch || ((ev.Event == "SessionStart" || ev.Event == "UserPromptSubmit" || (ev.Event == "Stop" && !created)) && x.stored == SessionWorking)):
			locked, err := modelUnknownLocked(ctx, t, x.ID)
			if err != nil {
				return nil, false, err
			}
			allowModel = !locked
		}
		if allowModel {
			sets, args = append(sets, "model = ?"), append(args, evModel)
			x.Model = evModel
		}
	}
	if a := actor.AgentName(); a != "" && a != x.Agent && created {
		x.Agent = a
	}
	// #nosec G202 -- fixed column assignments; values are bound
	if _, err := t.ExecContext(ctx, `UPDATE agent_sessions SET `+strings.Join(sets, ", ")+` WHERE id = ?`, append(args, x.ID)...); err != nil {
		return nil, false, err
	}
	if seen := x.LastSeenAt.UnixMilli(); at > seen {
		x.LastSeenAt = msTime(at)
	}
	if created {
		if err := s.sessionTimeline(ctx, t, x.ID, at, "started", "", 0, "", "", ev.Source, x.projectID, nil); err != nil {
			return nil, false, err
		}
		if x.Kind == SessionTask {
			if err := s.adoptLaunchClaims(ctx, t, actor, x); err != nil {
				return nil, false, err
			}
		}
	}
	return x, created, nil
}

// adoptLaunchClaims: a task session's launcher took its tasks for it before
// it started (wp start, a runner's session job: WP-1037), as the agent the
// session runs as, to give it the answer as its first prompt. The session
// didn't exist yet, so those runs have none; from its first hook on they are
// this session's, as if it had taken the tasks itself.
//
//   - Taking an epic hands out one of its open sub-tasks (takeUnder), so the
//     run may be on a task under the bound one.
//   - Starting a new session on a task another of the agent's sessions still
//     holds keeps that run (the launcher's take has no session to move it
//     to); the new session takes it over, as its own wp next KEY would
//     (renewClaim, WP-89). Only the bound task itself: a sub-task another
//     session holds was not this launch's.
func (s *Service) adoptLaunchClaims(ctx context.Context, t *tx, actor *Actor, x *AgentSession) error {
	now := s.nowMS()
	for _, key := range x.Tasks {
		id, err := s.resolveIssueID(ctx, t, key)
		if err != nil {
			continue
		}
		var run, issue int64
		err = t.QueryRowContext(ctx, `WITH RECURSIVE d(id) AS (SELECT ? UNION SELECT i.id FROM issues i JOIN d ON i.parent_id = d.id)
			SELECT r.id, r.issue_id FROM agent_runs r JOIN issues i ON i.id = r.issue_id
			WHERE r.issue_id IN (SELECT id FROM d) AND r.agent = ? AND r.user_id = ?
			  AND i.claimed_by = ? AND i.claimed_until > ?
			  AND r.id = (SELECT max(id) FROM agent_runs WHERE issue_id = r.issue_id AND agent = r.agent)
			  AND (r.ended_at IS NULL OR r.outcome = 'paused')
			  AND (r.session_id IS NULL OR (r.issue_id = ? AND r.session_id != ?))
			ORDER BY r.session_id IS NULL DESC, r.id DESC LIMIT 1`,
			id, x.Agent, x.userID, x.Agent, now, id, x.ID).Scan(&run, &issue)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `UPDATE agent_runs SET session_id = ? WHERE id = ?`, x.ID, run); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, issue, x.ID); err != nil {
			return err
		}
		x.issueID = sql.NullInt64{Int64: issue, Valid: true}
		s.recordRunChanges(ctx, t, actor, issue, x.Agent)
	}
	return nil
}

// projectForRepo is the project (that the person can see) a repo is attached
// to; 0 if none.
func (s *Service) projectForRepo(ctx context.Context, q queryer, actor *Actor, repo string) int64 {
	ids, err := queryIDs(ctx, q, `SELECT DISTINCT project_id FROM project_repos WHERE repo = ? COLLATE NOCASE ORDER BY project_id`, repo)
	if err != nil {
		return 0
	}
	for _, id := range ids {
		r, rerr := s.projectRole(ctx, q, actor, id)
		if rerr != nil {
			if readFault(rerr) {
				s.log.WarnContext(ctx, "project role failed", "id", id, "err", rerr)
			}
		}
		if r > RoleNone {
			return id
		}
	}
	return 0
}

// sessionTimeline appends to a session's timeline.
func (s *Service) sessionTimeline(ctx context.Context, q queryer, sessionID, at int64, kind, refType string, refID int64, label, url, detail string, project sql.NullInt64, data map[string]any) error {
	d := "{}"
	if len(data) > 0 {
		b, _ := json.Marshal(data)
		d = string(b)
	}
	var ref any
	if refID != 0 {
		ref = refID
	}
	_, err := q.ExecContext(ctx, `INSERT INTO session_events(session_id, kind, ref_type, ref_id, label, url, detail, project_id, data, created_at) VALUES (?,?,?,?,?,?,?,?,?,?)`,
		sessionID, kind, refType, ref, label, url, excerpt(detail, 500), nullInt(ptrInt(project)), d, at)
	return err
}

// applyHookEvent applies one event to the session row (state, excerpts,
// totals) and its side effects (requests).
func (s *Service) applyHookEvent(ctx context.Context, t *tx, actor *Actor, x *AgentSession, ev *HookEvent) error {
	at := s.hookTime(ev)
	setState := func(state, reason string) error {
		_, err := t.ExecContext(ctx, `UPDATE agent_sessions SET state = ?, wait_reason = ? WHERE id = ? AND last_seen_at <= ?`, state, reason, x.ID, at+1)
		return err
	}
	var err error
	var typedStepID int64
	switch ev.Event {
	case "SessionStart":
		ev.quiet, err = s.warmSessionStart(ctx, t, x, ev, at)
	case "UserPromptSubmit":
		if ev.typed, typedStepID, err = s.recogniseTypedWithStep(ctx, t, x.ID, ev); err == nil {
			ev.quiet, err = s.warmQuietPrompt(ctx, t, x, ev)
		}
	}
	if err != nil || ev.quiet {
		return err
	}
	if ev.Event == "SessionStart" || ev.Event == "UserPromptSubmit" {
		if err := s.bindSessionToStepTx(ctx, t, x, typedStepID, s.nowMS()); err != nil {
			return err
		}
	}
	switch ev.Event {
	case "SessionStart", "UserPromptSubmit":
		if _, err := t.ExecContext(ctx, `UPDATE agent_sessions SET finished_at = NULL, pending = '' WHERE id = ?`, x.ID); err != nil {
			return err
		}
	}
	switch ev.Event {
	case "SessionStart":
		if _, err := t.ExecContext(ctx, `UPDATE agent_sessions SET ended_at = NULL WHERE id = ?`, x.ID); err != nil {
			return err
		}
		if x.stored == SessionEnded {
			if err := s.sessionTimeline(ctx, t, x.ID, at, "started", "", 0, "", "", "resumed", x.projectID, nil); err != nil {
				return err
			}
		}
		if ev.Source == "clear" {
			if err := s.carryOverClear(ctx, t, x, at, false); err != nil {
				return err
			}
		}
		if err := s.takeProjectNotices(ctx, t, x, at); err != nil {
			return err
		}
		if ev.Source != "compact" {
			if _, err := t.ExecContext(ctx, `UPDATE agent_sessions SET active_human_prompt_id = NULL, delegation_human_prompt_id = NULL WHERE id = ?`, x.ID); err != nil {
				return err
			}
			if err := s.noteStrandedHere(ctx, t, actor, x, ev); err != nil {
				s.log.WarnContext(ctx, "stranded work here", "session", x.ID, "err", err)
			}
			if line := s.unpushedHere(ctx, t, cmp(ev.Repo, x.Repo), cleanCheckouts(ev.Checkouts), s.nowMS()); line != "" {
				if _, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO session_messages(session_id, body, step_key, created_by, created_at, passive) VALUES (?,?,?,NULL,?,1)`,
					x.ID, line, "unpushed:"+itoa64(x.ID), s.nowMS()); err != nil {
					s.log.WarnContext(ctx, "unpushed at session start", "session", x.ID, "err", err)
				}
			}
		}
		return setState(SessionWorking, "")
	case "UserPromptSubmit":
		if kept, err := s.sessionCommand(ctx, t, x, ev); err != nil {
			if SessionCommand(ev.Prompt) != "" {
				return err
			}
			s.log.WarnContext(ctx, "autopilot keep", "session", x.ID, "err", err)
		} else if kept != "" {
			ev.kept = kept
			if c := SessionCommand(ev.Prompt); c != "" && c != "keep" {
				return nil
			}
			return s.warmKept(ctx, t, x, at)
		}
		if err := s.warmPromptStarted(ctx, t, actor, x, ev, at); err != nil {
			return err
		}
		sets, args := []string{}, []any{}
		if p := strings.TrimSpace(ev.Prompt); p != "" {
			sets, args = append(sets, "last_prompt = ?"), append(args, excerpt(p, sessionPromptLine))
		}
		if title := strings.TrimSpace(ev.Title); title != "" {
			sets, args = append(sets, "title = ?"), append(args, excerpt(title, 200))
		}
		if len(sets) > 0 {
			// #nosec G202 -- fixed column assignments; values are bound
			if _, err := t.ExecContext(ctx, `UPDATE agent_sessions SET `+strings.Join(sets, ", ")+` WHERE id = ?`, append(args, x.ID)...); err != nil {
				return err
			}
		}
		if ev.Prompt == "" && ev.PromptWithheld {
			data := map[string]any{"withheld": true}
			if ev.NonHumanPrompt {
				data["non_human"] = true
			}
			if err := s.sessionTimeline(ctx, t, x.ID, at, "prompt", "", 0, "", "", PromptWithheldLine, x.projectID, data); err != nil {
				return err
			}
			if err := s.addDrop(ctx, t, actor, cmp(x.Machine, "unknown"), DropPromptTextWithheld, "UserPromptSubmit", 1, at); err != nil {
				return err
			}
		}
		if ev.Prompt != "" {
			var data map[string]any
			if p := strings.TrimSpace(ev.Prompt); utf8.RuneCountInString(p) > sessionPromptLine {
				data = map[string]any{"text": clipRunes(p, sessionPromptMax)}
			}
			if err := s.sessionTimeline(ctx, t, x.ID, at, "prompt", "", 0, "", "", excerpt(ev.Prompt, sessionPromptLine), x.projectID, data); err != nil {
				return err
			}
			if ev.typed != "" {
				if _, err := t.ExecContext(ctx, `UPDATE session_events SET typed_kind = ? WHERE id = (SELECT max(id) FROM session_events WHERE session_id = ? AND kind = 'prompt')`, ev.typed, x.ID); err != nil {
					return err
				}
			}
		}
		if err := s.noteNamedRefs(ctx, t, x, ev.Prompt, at); err != nil {
			return err
		}
		if err := s.takeProjectNotices(ctx, t, x, at); err != nil {
			return err
		}
		if err := s.expireOnPrompt(ctx, t, x.ID, at); err != nil {
			return err
		}
		if err := s.autopilotOnPrompt(ctx, t, x, ev); err != nil {
			s.log.WarnContext(ctx, "autopilot on prompt", "session", x.ID, "err", err)
		}
		return setState(SessionWorking, "")
	case "Notification":
		switch ev.NotificationType {
		case "idle_prompt", "permission_prompt", "agent_needs_input", "elicitation_dialog":
			if err := setState(SessionWaiting, ev.NotificationType); err != nil {
				return err
			}
			if err := s.sessionTimeline(ctx, t, x.ID, at, "waiting", "", 0, "", "", cmp(ev.Message, ev.NotificationType), x.projectID, map[string]any{"reason": ev.NotificationType}); err != nil {
				return err
			}
			t.emit(sessionEvent(EvSessionWaiting, x, map[string]any{"reason": ev.NotificationType}))
		}
		return nil
	case "PermissionDenied":
		return s.logRefusal(ctx, t, actor, x, ev, at)
	case "PreToolUse":
		if ev.Tool == "AskUserQuestion" {
			if err := s.requestFromAskUserQuestion(ctx, t, actor, x, ev, at); err != nil {
				return err
			}
			return setState(SessionWaiting, "agent_needs_input")
		}
		return nil
	case "PostToolUse":
		if ev.Tool == "AskUserQuestion" {
			if err := s.answeredInTerminal(ctx, t, x, ev, at); err != nil {
				return err
			}
			return setState(SessionWorking, "")
		}
		return s.closeRanInSession(ctx, t, x, ev)
	case "Stop":
		if ev.quiet, err = s.warmStop(ctx, t, x, ev, at); err != nil {
			return err
		}
		if err := s.recordWorkState(ctx, t, x, ev, at); err != nil {
			return err
		}
		sets, args := []string{"active_human_prompt_id = NULL"}, []any{}
		if m := strings.TrimSpace(ev.LastMessage); m != "" && !ev.quiet {
			sets, args = append(sets, "last_update = ?"), append(args, excerpt(m, 2000))
		}
		if ev.InputTokens > 0 || ev.OutputTokens > 0 {
			sets, args = append(sets, "input_tokens = max(input_tokens, ?)", "output_tokens = max(output_tokens, ?)"), append(args, ev.InputTokens, ev.OutputTokens)
		}
		if ev.ContextTokens > 0 {
			sets, args = append(sets, "context_tokens = ?"), append(args, ev.ContextTokens)
		}
		// #nosec G202 -- fixed column assignments; values are bound
		if _, err := t.ExecContext(ctx, `UPDATE agent_sessions SET `+strings.Join(sets, ", ")+` WHERE id = ?`, append(args, x.ID)...); err != nil {
			return err
		}
		if ev.quiet {
			return setState(SessionIdle, "")
		}
		if m := strings.TrimSpace(ev.LastMessage); m != "" {
			var data map[string]any
			if ev.Reason == StopEndedByShip {
				data = map[string]any{"ended_by": StopEndedByShip}
			}
			if err := s.sessionTimeline(ctx, t, x.ID, at, "update", "", 0, "", "", excerpt(m, 500), x.projectID, data); err != nil {
				return err
			}
		}
		if err := s.noteNamedRefs(ctx, t, x, ev.LastMessage, at); err != nil {
			return err
		}
		if err := s.statementsAtStop(ctx, t, x, ev.LastMessage, at); err != nil {
			s.log.WarnContext(ctx, "claim check", "session", x.ID, "err", err)
		}
		if err := s.autoFileQuestion(ctx, t, actor, x, ev, at); err != nil {
			return err
		}
		if err := s.recordTaskSummary(ctx, t, actor, x, ev, at); err != nil {
			s.log.WarnContext(ctx, "task summary", "session", x.ID, "err", err)
		}
		res, err := t.ExecContext(ctx, `DELETE FROM session_events WHERE session_id = ? AND kind != ? AND id < (SELECT id FROM session_events WHERE session_id = ? AND kind != ? ORDER BY id DESC LIMIT 1 OFFSET ?)`,
			x.ID, outstandingKind, x.ID, outstandingKind, sessionEventsKept)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			if err := s.addDrop(ctx, t, actor, cmp(x.Machine, "unknown"), DropSessionEventsTrim, "session_events", n, at); err != nil {
				return err
			}
		}
		s.emitAlignmentEval(t, x, ev)
		s.maybeEmitModelWatchAuditTx(ctx, t, x, ev, at)
		return setState(SessionIdle, "")
	case "SubagentStart", "SubagentStop":
		if err := s.sessionTimeline(ctx, t, x.ID, at, "subagent", "", 0, "", "", strings.ToLower(strings.TrimPrefix(ev.Event, "Subagent"))+" "+ev.AgentType, x.projectID,
			map[string]any{"agent_id": ev.AgentID, "agent_type": ev.AgentType}); err != nil {
			return err
		}
		if ev.Event == "SubagentStop" {
			return s.recordOwnReview(ctx, t, actor, x, ev, at)
		}
		return nil
	case "SessionEnd":
		if ev.InputTokens > 0 || ev.OutputTokens > 0 {
			if _, err := t.ExecContext(ctx, `UPDATE agent_sessions SET input_tokens = max(input_tokens, ?), output_tokens = max(output_tokens, ?) WHERE id = ?`,
				ev.InputTokens, ev.OutputTokens, x.ID); err != nil {
				return err
			}
		}
		if ev.ContextTokens > 0 {
			if _, err := t.ExecContext(ctx, `UPDATE agent_sessions SET context_tokens = ? WHERE id = ?`, ev.ContextTokens, x.ID); err != nil {
				return err
			}
		}
		if _, err := t.ExecContext(ctx, `UPDATE agent_sessions SET state = 'ended', wait_reason = '', ended_at = ?, active_human_prompt_id = NULL, delegation_human_prompt_id = NULL WHERE id = ?`, at, x.ID); err != nil {
			return err
		}
		if err := s.sessionTimeline(ctx, t, x.ID, at, "ended", "", 0, "", "", ev.EndReason, x.projectID, nil); err != nil {
			return err
		}
		if err := s.expireOnEnd(ctx, t, x.ID, at); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM typed_prompts WHERE session_id = ?`, x.ID); err != nil {
			return err
		}
		if err := warmEnded(ctx, t, x.ID, at, ev.EndReason); err != nil {
			return err
		}
		var starting int
		if err := t.QueryRowContext(ctx, `SELECT count(*) FROM autopilot_steps WHERE session_id = ? AND state = ?`, x.ID, StepStarting).Scan(&starting); err != nil {
			return err
		}
		if starting == 0 {
			if err := s.strandOnEnd(ctx, t, x, ev, at); err != nil {
				return err
			}
		}
		if err := t.part(ctx, func() error {
			return s.tellUnpushed(ctx, t, x, s.loadWorkState(ctx, t, x.ID), endedHow(ev.EndReason))
		}); err != nil {
			s.log.WarnContext(ctx, "unpushed at session end", "session", x.ID, "err", err)
		}
		if ev.EndReason == "clear" {
			if err := s.carryOverClear(ctx, t, x, at, true); err != nil {
				return err
			}
		}
		reason, why := "ended", "the session ended"
		if ev.EndReason == "clear" {
			reason, why = StopCleared, "you cleared the session"
		}
		starting = 0
		_ = t.QueryRowContext(ctx, `SELECT count(*) FROM autopilot_steps WHERE session_id = ? AND state = ?`, x.ID, StepStarting).Scan(&starting)
		if starting == 0 {
			if err := s.stopStep(ctx, t, x.ID, reason, why); err != nil {
				s.log.WarnContext(ctx, "autopilot at session end", "session", x.ID, "err", err)
			}
		}
		if ev.EndReason != "clear" {
			// A started autopilot dispatch whose session just ended releases its active_issue lock immediately.
			if _, err := t.ExecContext(ctx, `UPDATE autopilot_steps SET active_issue = NULL
				WHERE active_issue IS NOT NULL AND state = ? AND next_session = ?`, StepStarted, x.ID); err != nil {
				s.log.WarnContext(ctx, "clear active dispatch at session end", "session", x.ID, "err", err)
			}
			// Release structured stage session ownership when a session ends cleanly
			// (non-/clear; /clear migrates ownership via carryOverClear) (WP-2679).
			if s.stages != nil {
				if err := s.stages.UnbindSessionTx(ctx, t.Tx, 0, x.ID); err != nil {
					return err
				}
			}
		}
		s.maybeEmitModelWatchAuditTx(ctx, t, x, ev, at)
		t.emit(sessionEvent(EvSessionEnded, x, map[string]any{"reason": ev.EndReason}))
		return nil
	}
	return nil
}

// clearWindow is how far apart the two halves of a /clear may be heard.
const clearWindow = 2 * time.Minute

// carryOverClear: /clear ends a Claude Code session and starts another in
// the same terminal, under a new id. What Waypoint holds for the old one
// goes to the new one: its babysits and their news not yet delivered, and
// the tasks it was working on (WP-253). Autopilot's step doesn't go: a
// person who clears a session has taken it (WP-1319, which ends WP-307's
// carrying it over). The two hooks can arrive in either
// order, so each looks for the other half: ended says x is the old session,
// otherwise x is the new one.
func (s *Service) carryOverClear(ctx context.Context, t *tx, x *AgentSession, at int64, ended bool) error {
	var from, to int64
	var err error
	if ended {
		from = x.ID
		err = t.QueryRowContext(ctx, `SELECT s.id FROM agent_sessions s WHERE s.user_id = ? AND s.machine = ? AND s.cwd = ? AND s.t3_thread_id = ? AND s.id != ? AND s.ended_at IS NULL
			AND s.started_at BETWEEN ? AND ? AND EXISTS (SELECT 1 FROM session_events e WHERE e.session_id = s.id AND e.kind = 'started' AND e.detail = 'clear')
			ORDER BY s.started_at DESC LIMIT 1`, x.userID, x.Machine, x.Cwd, x.T3ThreadID, x.ID, at-clearWindow.Milliseconds(), at+clearWindow.Milliseconds()).Scan(&to)
	} else {
		to = x.ID
		err = t.QueryRowContext(ctx, `SELECT s.id FROM agent_sessions s WHERE s.user_id = ? AND s.machine = ? AND s.cwd = ? AND s.t3_thread_id = ? AND s.id != ? AND s.state = 'ended'
			AND s.ended_at BETWEEN ? AND ? AND EXISTS (SELECT 1 FROM session_events e WHERE e.session_id = s.id AND e.kind = 'ended' AND e.detail = 'clear')
			ORDER BY s.ended_at DESC LIMIT 1`, x.userID, x.Machine, x.Cwd, x.T3ThreadID, x.ID, at-clearWindow.Milliseconds(), at+clearWindow.Milliseconds()).Scan(&from)
	}
	if errors.Is(err, sql.ErrNoRows) || x.Cwd == "" {
		return nil
	} else if err != nil {
		return err
	}
	for _, q := range []string{
		`UPDATE babysits SET session_id = ? WHERE session_id = ? AND ended_at IS NULL`,
		`UPDATE session_messages SET session_id = ? WHERE session_id = ? AND state = 'queued' AND step_key LIKE 'babysit:%'`,
		`UPDATE agent_runs SET session_id = ? WHERE session_id = ? AND (ended_at IS NULL OR (outcome = 'paused'
			AND id = (SELECT max(id) FROM agent_runs r WHERE r.issue_id = agent_runs.issue_id AND r.agent = agent_runs.agent)))`,
	} {
		if _, err := t.ExecContext(ctx, q, to, from); err != nil {
			return err
		}
	}
	// Carry open and undelivered requests across /clear so requests filed
	// without --issue stay attached to the /clear successor (Audit 6318.1).
	if _, err := t.ExecContext(ctx, `UPDATE requests SET session_id = ?
		WHERE session_id = ? AND user_id = ? AND delivered_at IS NULL AND via = ''`, to, from, x.userID); err != nil {
		return err
	}
	if s.stages != nil {
		if err := s.stages.CarryOverSessionTx(ctx, t.Tx, from, to); err != nil {
			return err
		}
	}
	// Re-check queued wakeups (stage, safety_release, request, pr_merge) and
	// waiting PR-merge watches against threadWakeupCurrent before carrying them
	// across /clear, matching moveOrphanMessages and rehomeThreadWakeups
	// (Audit 6036.3).
	wrows, err := t.QueryContext(ctx, `SELECT id, step_key FROM session_messages
		WHERE session_id = ? AND state = 'queued'
		  AND (step_key LIKE 'stage:%' OR step_key LIKE 'safety_release:%' OR step_key LIKE 'request:%' OR step_key LIKE 'pr_merge:%')
		ORDER BY id`, from)
	if err != nil {
		return err
	}
	type clearMsg struct {
		id  int64
		key string
	}
	var wakeups []clearMsg
	for wrows.Next() {
		var m clearMsg
		if serr := wrows.Scan(&m.id, &m.key); serr != nil {
			_ = wrows.Close()
			return serr
		}
		wakeups = append(wakeups, m)
	}
	err = wrows.Err()
	_ = wrows.Close()
	if err != nil {
		return err
	}
	for _, m := range wakeups {
		if err := s.transferQueuedWakeup(ctx, t, x.userID, to, m.id, from, m.key, false); err != nil {
			return err
		}
	}
	srows, err := t.QueryContext(ctx, `SELECT id, pr_id, expires_at FROM pr_merge_subscriptions
		WHERE session_id = ? AND user_id = ? AND state = ? ORDER BY id`, from, x.userID, PRMergeSubWaiting)
	if err != nil {
		return err
	}
	var subs []mergeWatchTransfer
	for srows.Next() {
		var sub mergeWatchTransfer
		if serr := srows.Scan(&sub.id, &sub.prID, &sub.expiresAt); serr != nil {
			_ = srows.Close()
			return serr
		}
		sub.fromSessionID = from
		subs = append(subs, sub)
	}
	err = srows.Err()
	_ = srows.Close()
	if err != nil {
		return err
	}
	return s.transferPRMergeWatches(ctx, t, x.userID, to, subs)
}

// afterDispatch runs the parts of dispatch that belong to agent sessions and
// requests (WP-D16): runner jobs that finish update the requests they ran
// for, and what an actor does in a session is recorded on it.
func (s *Service) afterDispatch(ctx context.Context, actor *Actor, events []*Event) {
	nudgeWatches := false
	nudgeBabysit := false
	for _, e := range events {
		switch e.Kind {
		case EvPRUpdated, EvPRActivity, EvExternalPRMerged, EvExternalPRClosed, EvIssueStatus, EvSessionFinished, EvSessionEnded:
			nudgeWatches = true
		case EvIssueUpdated:
			if e.Field == "relation" {
				nudgeWatches = true
			}
		case EvBabysit, EvPRComment:
			nudgeBabysit = true
		case EvRunnerJobFinished:
			s.watchJobFinished(ctx, e)
			s.requestJobFinished(ctx, e)
			s.babysitJobFinished(ctx, e)
			s.sessionMessageJobFinished(ctx, e)
			s.autopilotJobFinished(ctx, e)
			s.auditJobFinished(ctx, e)
			s.cacheWarmJobFinished(ctx, e)
			s.reviewCompactFinished(ctx, e)
			s.prepAgentJobFinished(ctx, e)
			s.reconcileJobFinished(ctx, e)
		case EvCodeAudit:
			s.codeAuditEvent(ctx, e)
		case EvRunnerJobUpdated:
			s.requestJobStarted(ctx, e)
			s.reconcileJobStarted(ctx, e)
		case EvRequestCreated, EvRequestUpdated:
			s.notifyRequestEvent(ctx, e)
		}
		switch e.Kind {
		case EvSessionFinished, EvRequestUpdated:
			s.followUpEvents(ctx, e)
		}
	}
	if nudgeWatches {
		s.nudgeRequestWatches()
	} else if nudgeBabysit {
		s.nudgeBabysitStaleRequests()
	}
	if actor != nil && actor.Session != 0 {
		s.recordSessionEvents(ctx, actor, events)
	}
}

// recordSessionEvents notes what an actor did in its session, from the
// events its changes emitted (one batched insert).
func (s *Service) recordSessionEvents(ctx context.Context, actor *Actor, events []*Event) {
	type row struct {
		kind, refType, label, url, detail string
		refID                             int64
		project                           int64
		data                              map[string]any
	}
	var rows []row
	var claimed int64
	for _, e := range events {
		switch e.Kind {
		case EvIssueCreated:
			rows = append(rows, row{"issue_created", "issue", e.IssueKey, "/issue/" + e.IssueKey, e.New, e.IssueID, e.ProjectID,
				map[string]any{"category": e.Data["category"]}})
		case EvIssueStatus:
			if cat, _ := e.Data["new_category"].(string); isClosed(cat) {
				if old, _ := e.Data["old_category"].(string); !isClosed(old) {
					rows = append(rows, row{"issue_closed", "issue", e.IssueKey, "/issue/" + e.IssueKey, e.New, e.IssueID, e.ProjectID, nil})
				}
			}
		case EvIssueCommented:
			rows = append(rows, row{"comment", "issue", e.IssueKey, "/issue/" + e.IssueKey, e.New, e.IssueID, e.ProjectID, nil})
		case EvIssueLinked:
			if e.Field == "pull" {
				rows = append(rows, row{"pr_linked", "issue", e.IssueKey, e.New, e.IssueKey + " linked to " + e.New, e.IssueID, e.ProjectID, nil})
			}
		case EvIssueUpdated:
			if e.Field == "claim" && e.New != "" {
				claimed = e.IssueID
				rows = append(rows, row{"claimed", "issue", e.IssueKey, "/issue/" + e.IssueKey, "", e.IssueID, e.ProjectID, nil})
			}
		}
	}
	if len(rows) == 0 {
		return
	}
	at := s.nowMS()
	err := func() error {
		sqlTx, err := s.db.W.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = sqlTx.Rollback() }()
		for _, r := range rows {
			if err := s.sessionTimeline(ctx, sqlTx, actor.Session, at, r.kind, r.refType, r.refID, r.label, r.url, r.detail,
				sql.NullInt64{Int64: r.project, Valid: r.project != 0}, r.data); err != nil {
				return err
			}
		}
		if claimed != 0 {
			if _, err := sqlTx.ExecContext(ctx, `UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, claimed, actor.Session); err != nil {
				return err
			}
		}
		return sqlTx.Commit()
	}()
	if err != nil {
		s.log.WarnContext(ctx, "record session events", "session", actor.Session, "err", err)
		return
	}
	s.publishSession(ctx, actor.Session)
}

// noteSession records something an actor did in its session that isn't an
// event (a page written, a glossary term, a design note).
func (s *Service) noteSession(ctx context.Context, actor *Actor, kind, refType string, refID int64, label, url string, project *int64) {
	if actor == nil || actor.Session == 0 {
		return
	}
	var pid sql.NullInt64
	if project != nil {
		pid = sql.NullInt64{Int64: *project, Valid: true}
	}
	if err := s.sessionTimeline(ctx, s.db.W, actor.Session, s.nowMS(), kind, refType, refID, label, url, "", pid, nil); err != nil {
		s.log.WarnContext(ctx, "record session event", "kind", kind, "err", err)
		return
	}
	s.publishSession(ctx, actor.Session)
}
