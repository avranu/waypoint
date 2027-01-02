package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/core/modelselect"
	"git.jmann.me/claude/waypoint/internal/core/pipeline"
	"git.jmann.me/claude/waypoint/internal/core/prchurn"
	"git.jmann.me/claude/waypoint/internal/opencode"
)

const (
	auditSource = "audit"
	// EvCodeAudit: an audit changed (New: its status; Field "fix" when a
	// fix task was asked for). Not the audit log, which is something else.
	EvCodeAudit = "code_audit.updated"
	// NotifyAudit: an audit you asked for finished.
	NotifyAudit = "audit"

	AuditQueued    = "queued"
	AuditRunning   = "running"
	AuditDone      = "done"
	AuditFailed    = "failed"
	AuditLimited   = "limited"
	AuditCancelled = "cancelled"

	auditTimeout = 2700
	// AuditCLITimeoutSecs and AuditGatewayTimeoutSecs are the runner job's time
	// for an audit by a CLI model and by the gateway's agent, before a helper
	// panel's extra: what wp says of how long an audit may take.
	AuditCLITimeoutSecs     = auditTimeout
	AuditGatewayTimeoutSecs = gatewayAuditTimeout
	auditMaxRetries         = 3
	// auditUnreadableRetries: times the chain's last runner model is asked
	// again after an answer out of form.
	auditUnreadableRetries = 1
	auditRetryStep         = 15 * time.Minute
	auditInstructionsMax   = 2000
	// auditMaxFindings is the top of the max_findings option a person sets
	// (audit_criteria.go): how many are shown at a time, the guard's number
	// (findingsGuard), not what the model is asked for or what is kept.
	auditMaxFindings = findingsGuard
	auditMaxModels   = 6
	// findingsGuard is the most findings any audit keeps (WP-1320,
	// WP-ADR141): a guard against a runaway answer, not a number anyone is
	// asked to stay under. A review round's reviewer isn't told it, an
	// ordinary audit's answer over its max_findings is kept whole, and the
	// Haiku panel's findings don't compete with the reviewer's for room
	// below it. Past it the worst are kept (the reviewer's before the
	// panel's within a severity) and the audit's summary says how many the
	// answer held and how many are kept; the answer's text stays in the
	// audit (its spacing flattened, to 60,000 characters), with the
	// findings cut here after it, and the panel's runs in its helper runs.
	// (auditGuard: a check of marks has more room.)
	findingsGuard = 100
)

// FindingsGuard is findingsGuard for the runner, whose check of
// the reviewer's findings is sized by it.
const FindingsGuard = findingsGuard

var (
	auditTargets       = []string{"repo", "branch", "commit", "range", "recent", "pr"}
	auditSeverities    = []string{"critical", "high", "medium", "low"}
	auditFindingStates = []string{"open", "confirmed", "fixed", "rejected"}
)

// DefaultAuditInstructions is what an audit looks for when nobody says.
const DefaultAuditInstructions = "Find the defects most likely to hurt the people who use or run this code: bugs, security holes, lost data and errors handled wrongly."

// cursorAuditChain is the default direct-Cursor entry when nobody names a
// model (WP-347, WP-2570, WP-ADR178): effort is part of competence selection,
// not a fallback ladder, so we do not cascade grok-4.7-high -> grok-4.7-medium
// against the same Cursor pool. Adaptive effort scoring comes in WP-2573.
var cursorAuditChain = []AgentModel{{CLI: "cursor", Model: "grok-4.7-medium"}}

// footprintGatewayChain is the non-scarce / abundant-pool chain preferred for
// AuditFootprint when a gateway is configured and no explicit models are set
// (WP-2570, WP-ADR178): prefer gateway/free at reviewFloorBar, then
// gateway/audit at reviewFloorBar, preserving finite CLI pools.
var footprintGatewayChain = []AgentModel{
	{CLI: GatewayCLI, Model: gatewayFreeModel},
	{CLI: GatewayCLI, Model: gatewayAuditModel},
}

// isGatewayRouteModel reports whether m is a gateway pool/purpose route (rather
// than a single named model), so reviewFloorBar applies to it.
func isGatewayRouteModel(m AgentModel) bool {
	return m.CLI == GatewayCLI && (m.Model == gatewayAuditModel || m.Model == gatewayFreeModel)
}

func isDefaultFootprintModels(purpose string, models []string) bool {
	return purpose == AuditFootprint && slices.Equal(models, auditModelNames(footprintGatewayChain))
}

// defaultAuditChain is the models of an audit nobody named any for: a pull
// request's own audit, an automation's, a review round's, wp audit by hand.
// With an LLM gateway it is Grok 4.7 through Cursor on a runner, then the
// gateway's audit purpose: the Cursor plan is spent on single-model
// adversarial audits (WP-1725, WP-ADR155, WP-ADR178), while multi-model
// councils route Grok gateway-first for OpenLLMs /feedback ranking (WP-2067,
// after OPEN-153). The gateway (WP-871, WP-ADR84) still runs the audit when
// Cursor can't: advanceAudit passes a Cursor entry over when no runner with
// Cursor is online, CheckAudits when none took its job in auditRunnerWait, and
// settleAudit goes on after any failure of one. A Waypoint with no gateway
// asks Cursor on the runner alone.
func (s *Service) defaultAuditChain(ctx context.Context) []AgentModel {
	return s.resolvedAuditChain(ctx)
}

// defaultAuditChainFor resolves the default chain for purpose and owner.
// Auxiliary scope checks (AuditFootprint) prefer a non-scarce gateway chain
// (gateway/free -> gateway/audit at reviewFloorBar) when a gateway is
// configured, a runner can send gateway tasks, and no explicit admin custom
// model list is set; otherwise they fall back cleanly to defaultAuditChain
// (WP-2570, WP-ADR178).
func (s *Service) defaultAuditChainFor(ctx context.Context, purpose string, owner int64) []AgentModel {
	if purpose == AuditFootprint {
		st, err := readAuditModelSettings(ctx, s.db.R)
		if err == nil && len(st.Models) == 0 {
			if _, _, why := s.gatewayTasksLLM(ctx); why == "" && s.auditRunnersWhy(ctx, owner, footprintGatewayChain) == "" {
				return slices.Clone(footprintGatewayChain)
			}
		}
	}
	return s.defaultAuditChain(ctx)
}

// auditRunnerWait is how long a model that isn't its chain's last waits for
// a runner to take its job before the next model is asked. An audit runs in
// a runner's light lane, beside its sessions, so a job nobody took in this
// long is one whose runner went away or is full of audits.
const auditRunnerWait = 20 * time.Minute

// hasOnlineAuditCLI reports whether ownerID has an online runner that can take
// an audit job for cli, without failing open on synthetic/incomplete job inputs.
func (s *Service) hasOnlineAuditCLI(ctx context.Context, ownerID int64, cli string) bool {
	all, err := s.ownerRunners(ctx, ownerID)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read runners for audit CLI check", "owner", ownerID, "cli", cli, "err", err)
		}
		return false
	}
	return slices.ContainsFunc(all, func(r *Runner) bool {
		return r.Online && runnerCanTake(r, jobNeeds{kind: JobAudit, cli: cli})
	})
}

// hasOnlineRunner: one of the owner's runners that is online could take the
// job in. It returns false for JobReview inputs naming an unconfined CLI
// (which no runner can ever take), and stays true when other input checks or
// the runner lookup can't decide (synthetic probes or transient DB read errors).
func (s *Service) hasOnlineRunner(ctx context.Context, ownerID int64, kind string, in json.RawMessage) bool {
	needs, _, _, err := checkRunnerInput(kind, in)
	if err != nil {
		if kind == JobReview {
			var aj struct {
				CLI string `json:"cli"`
			}
			if json.Unmarshal(in, &aj) != nil || !slices.Contains(reviewCLIs, aj.CLI) {
				return false
			}
		}
		return true
	}
	all, err := s.ownerRunners(ctx, ownerID)
	if err != nil {
		return true
	}
	return slices.ContainsFunc(all, func(r *Runner) bool { return r.Online && runnerCanTake(r, needs) })
}

// runnerCanTakeOnline reports whether runnerID belongs to ownerID, is online,
// is not draining, and can take a job of kind with input in. Used to pin
// warm-resume audit jobs to the runner holding the warm worktree/session when
// multiple runners are online (WP-2839).
func (s *Service) runnerCanTakeOnline(ctx context.Context, ownerID, runnerID int64, kind string, in json.RawMessage) bool {
	if runnerID == 0 || ownerID == 0 {
		return false
	}
	needs, _, _, err := checkRunnerInput(kind, in)
	if err != nil {
		return false
	}
	all, err := s.ownerRunners(ctx, ownerID)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(all, func(r *Runner) bool {
		return r.ID == runnerID && r.Online && (r.Capacity == nil || r.Capacity.DrainingFor == "") && runnerCanTake(r, needs)
	})
}

// runnerCanTakeAuditModelOnline reports whether runnerID belongs to ownerID,
// is online, is not draining, and can take an audit job for model m.
func (s *Service) runnerCanTakeAuditModelOnline(ctx context.Context, ownerID, runnerID int64, m AgentModel) bool {
	if runnerID == 0 || ownerID == 0 {
		return false
	}
	needs := jobNeeds{kind: JobAudit, cli: m.CLI}
	if m.CLI == GatewayCLI {
		needs = jobNeeds{kind: JobAudit, feature: FeatureGatewayAudit}
	}
	all, err := s.ownerRunners(ctx, ownerID)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(all, func(r *Runner) bool {
		return r.ID == runnerID && r.Online && (r.Capacity == nil || r.Capacity.DrainingFor == "") && runnerCanTake(r, needs)
	})
}

// hasOnlineOpenLLMsAuditRunner reports whether ownerID has an online runner
// that can take audit job in AND run its helpers via OpenLLMs — either through
// Waypoint server's authenticated OpenLLMs gateway proxy (FeatureGatewayHelpers,
// WP-2742) or via local opencode + FeatureOpenLLMs (WP-2514, WP-2538).
func (s *Service) hasOnlineOpenLLMsAuditRunner(ctx context.Context, ownerID int64, in AgentJob) bool {
	raw, err := json.Marshal(in)
	if err != nil {
		return false
	}
	needs, _, _, err := checkRunnerInput(JobAudit, raw)
	if err != nil {
		return false
	}
	all, err := s.ownerRunners(ctx, ownerID)
	if err != nil || len(all) == 0 {
		return false
	}
	serverGW := s.hasGatewayHelpers(ctx)
	return slices.ContainsFunc(all, func(r *Runner) bool {
		return openLLMsHelperReady(r, serverGW) && runnerCanTake(r, needs)
	})
}

// CodeAudit is an audit as callers see it.
type CodeAudit struct {
	ID           int64  `json:"id"`
	Project      string `json:"project"`
	ProjectName  string `json:"project_name"`
	Repo         string `json:"repo"`
	Target       string `json:"target"`
	Ref          string `json:"ref,omitempty"`
	Base         string `json:"base,omitempty"`
	PRID         *int64 `json:"pr_id,omitempty"`
	PRNumber     int    `json:"pr_number,omitempty"`
	PRURL        string `json:"pr_url,omitempty"`
	Title        string `json:"title"`
	Instructions string `json:"instructions"`
	// The criteria (WP-548): a recent target's period as asked (7d,
	// 2026-10-28) and its start; the focus areas' keys; the paths read or
	// left out; the lowest severity reported ("": all); how many findings are
	// shown at a time (WP-1421: not a limit on what is kept).
	Since       string     `json:"since,omitempty"`
	SinceAt     *time.Time `json:"since_at,omitempty"`
	Focus       []string   `json:"focus"`
	Paths       []string   `json:"paths"`
	Exclude     []string   `json:"exclude"`
	MinSeverity string     `json:"min_severity,omitempty"`
	MaxFindings int        `json:"max_findings,omitempty"`
	// What the runner read: the commits the change ran from and to, and
	// how many commits that is (none when it isn't known).
	FromSHA     string `json:"from_sha,omitempty"`
	ToSHA       string `json:"to_sha,omitempty"`
	CommitCount *int   `json:"commit_count,omitempty"`
	// FollowUpOf is the earlier audited head this audit read the change
	// since, once the runner made that range; "" for a full audit, and for a
	// follow-up that fell back to the whole change (WP-1938).
	FollowUpOf string `json:"follow_up_of,omitempty"`
	// Purpose is "" for an audit, footprint for the drift guard's check of
	// a pull request's fix-up rounds against its task (WP-440).
	Purpose string `json:"purpose,omitempty"`
	// Weakest is the quality bar of an audit through the LLM gateway:
	// the weakest model it accepts, by the name the gateway rates (WP-916,
	// trustedAuditBar). An audit whose chain asks the gateway to choose has
	// one at least reviewFloorBar (WP-1440); "" is a chain of models named
	// for it, or no gateway.
	Weakest     string         `json:"weakest,omitempty"`
	Models      []string       `json:"models"`
	PostComment bool           `json:"post_comment"`
	Fix         bool           `json:"fix"`
	Status      string         `json:"status"`
	Slot        int            `json:"slot"`
	JobID       *int64         `json:"job_id,omitempty"`
	JobState    string         `json:"job_state,omitempty"`
	Attempts    []AuditAttempt `json:"attempts"`
	Retries     int            `json:"retries"`
	RetryAt     *time.Time     `json:"retry_at,omitempty"`
	Model       string         `json:"model,omitempty"`
	Summary     string         `json:"summary,omitempty"`
	Answer      string         `json:"answer,omitempty"`
	// Shown is how many findings are listed at a time (AuditShown), worked
	// out when the audit is read, never stored (WP-1421).
	Shown       int                `json:"shown"`
	Error       string             `json:"error,omitempty"`
	Tokens      map[string]any     `json:"tokens,omitempty"`
	CommentURL  string             `json:"comment_url,omitempty"`
	FixIssue    string             `json:"fix_issue,omitempty"`
	RequestedBy *UserRef           `json:"requested_by,omitempty"`
	Agent       string             `json:"agent,omitempty"`
	Via         string             `json:"via,omitempty"`
	Automation  string             `json:"automation,omitempty"`
	CreatedAt   time.Time          `json:"created_at"`
	StartedAt   *time.Time         `json:"started_at,omitempty"`
	FinishedAt  *time.Time         `json:"finished_at,omitempty"`
	Counts      AuditCounts        `json:"counts"`
	Findings    []CodeAuditFinding `json:"findings,omitempty"`
	URL         string             `json:"url"`
	CanEdit     bool               `json:"can_edit"`
	// Helpers are the Haiku checks the runner runs around the model
	// (WP-1320, review_helpers.go), and HelperRuns how each went (read
	// with the findings).
	Helpers    *AuditHelpers    `json:"helpers,omitempty"`
	HelperRuns []AuditHelperRun `json:"helper_runs,omitempty"`
	// RequeuedAs is the replacement audit created when this audit was
	// cancelled with requeue (CancelAndRequeueAudit, WP-2155).
	RequeuedAs *int64 `json:"requeued_as,omitempty"`
	// WarmSession and WarmUntil (unix ms) record the runner's retained warm
	// CLI session lease on finished audits so repeat passes within the prompt
	// cache window can resume warm instead of cold-starting (WP-2573, WP-ADR178).
	WarmSession string `json:"warm_session,omitempty"`
	WarmUntil   int64  `json:"warm_until,omitempty"`

	projectID                int64
	forgeID                  int64
	chain                    []AgentModel
	prompt                   string
	ownerID                  int64
	requestedBy              int64
	automationID             int64
	sessionID                int64
	blocking                 bool
	fixIssueID               int64
	requestKey               string
	overRef                  string
	authorModel              string
	targetFamily             string
	excludeFamilies          []string
	gatewayPaid              string
	noOpenLLMsFeedback       bool
	explicitModels           bool
	reviewText, roundContext string
	claims                   string
}

// AuditCounts sums an audit's findings.
type AuditCounts struct {
	Total int `json:"total"`
	// Open counts the findings still to do: not yet decided, or confirmed
	// and not yet fixed.
	Open     int `json:"open"`
	Critical int `json:"critical"`
	High     int `json:"high"`
	Medium   int `json:"medium"`
	Low      int `json:"low"`
}

// CodeAuditFinding is one thing an audit reported.
type CodeAuditFinding struct {
	rowID    int64
	ID       string `json:"id"` // "12.3": audit 12, finding 3
	Ordinal  int    `json:"ordinal"`
	Title    string `json:"title"`
	Path     string `json:"path,omitempty"`
	Line     int    `json:"line,omitempty"`
	Severity string `json:"severity"`
	Problem  string `json:"problem"`
	Confirm  string `json:"confirm,omitempty"`
	State    string `json:"state"`
	Note     string `json:"note,omitempty"`
	Issue    string `json:"issue,omitempty"`
	// FilingVoid is set when Issue is canceled (won't do, duplicate) and no
	// open issue stands for it (filingVoid*SQL consts): the filing came to nothing,
	// so the finding is to do again (findingFiled, WP-1554). loadFindings
	// sets it.
	FilingVoid bool       `json:"filing_void,omitempty"`
	By         string     `json:"by,omitempty"` // who decided its state
	At         *time.Time `json:"at,omitempty"`
	URL        string     `json:"url,omitempty"` // the line on the forge
	// Verdict is a Haiku check's of the finding against the code
	// (confirmed, refuted, unsupported; "" not checked), VerdictNote its
	// evidence, and Lead the panel leads (check.n, comma separated) the runner
	// says it was made from (WP-1320).
	Verdict     string `json:"verdict,omitempty"`
	VerdictNote string `json:"verdict_note,omitempty"`
	Lead        string `json:"lead,omitempty"`
	// Evidence is what a rejection gave as showing the finding wrong;
	// DecidedModel and DecidedEffort the model an agent that rejected it ran
	// as, and DecidedStrength how that compared with the finder's (WP-1825).
	Evidence        string `json:"evidence,omitempty"`
	DecidedAgent    string `json:"decided_agent,omitempty"`
	DecidedModel    string `json:"decided_model,omitempty"`
	DecidedEffort   string `json:"decided_effort,omitempty"`
	DecidedStrength string `json:"decided_strength,omitempty"`
	// RefersTo is the id (c12 or 12.3) of the earlier point of the change's
	// ledger this finding is about, as its reviewer named it (WP-1912).
	RefersTo        string `json:"refers_to,omitempty"`
	decidedByPerson bool
}

// AuditAttempt is one model's go at an audit.
type AuditAttempt struct {
	Model        string `json:"model"`               // as the chain names it
	Ran          string `json:"ran,omitempty"`       // what it ran on when Waypoint raised it (WP-2405) or served_model for opencode/openllms
	Escalated    bool   `json:"escalated,omitempty"` // true when claim-time escalation rewrote this attempt's job (WP-2723)
	Job          int64  `json:"job,omitempty"`
	Round        int    `json:"round"`                   // 0, then 1… for each retry of a busy chain
	Outcome      string `json:"outcome"`                 // answered, unreadable, busy, spent, timeout, model, unavailable, error, cancelled
	GatewayError string `json:"gateway_error,omitempty"` // gateway_error kind from a gateway job result, when set
	Error        string `json:"error,omitempty"`
	// Outage: the model gave no answer because its provider, its allowance
	// or a runner for it was out, not because it did the work badly. It is
	// set where the attempt is recorded, from what is known there, so nothing
	// reads Error to find out (verifyAuditOutage, WP-2457).
	Outage bool `json:"outage,omitempty"`
	// LeftOut says what the runner left out of the checkout it sent a
	// gateway model (binary files, large ones, files out of scope), e.g.
	// "350 binary files (16.9 MiB)"; "" when nothing, or no gateway model.
	LeftOut string `json:"left_out,omitempty"`
	At      int64  `json:"at"`
	// QueuedAt and TakenAt (ms) are when the attempt's runner job was queued
	// and when a runner took it, so the wait for a runner shows (WP-1916);
	// 0 on an attempt no runner took.
	QueuedAt int64 `json:"queued_at,omitempty"`
	TakenAt  int64 `json:"taken_at,omitempty"`
	// Rerun marks the attempt after which a pull request's own audit was
	// queued to run its whole chain once more (WP-1916).
	Rerun bool `json:"rerun,omitempty"`
	// FellBackTo marks the attempt after which Waypoint added this model
	// (claude/sonnet) to the end of the chain as its local fallback
	// (tryLocalAuditFallback, WP-2101): the chain's last entry is then
	// Waypoint's, not what was asked.
	FellBackTo string `json:"fell_back_to,omitempty"`
}

// AuditInput asks for an audit.
type AuditInput struct {
	Project string `json:"project"`
	Repo    string `json:"repo"`
	// Target is repo, branch, commit, range, recent or pr; empty: pr when
	// PR or PRID is set, recent when Since is, range when Ref has "..",
	// else repo.
	Target string `json:"target"`
	// Ref: the branch, the commit, the range ("A..B"), the branch whose
	// recent changes are read, or what to check out for a repository's
	// audit (empty: the default branch).
	Ref string `json:"ref"`
	// Since: a recent target's period, 24h, 7d, 2w, 1mo or a date
	// (default 7d): what landed on the branch since then.
	Since string `json:"since"`
	// Focus: areas to look hardest at (AuditDefaults.Focus keys).
	Focus []string `json:"focus"`
	// Paths and Exclude: the parts of the repository to read, and to leave
	// out (paths or globs from its root).
	Paths   []string `json:"paths"`
	Exclude []string `json:"exclude"`
	// MinSeverity: report nothing below it (empty: everything).
	MinSeverity string `json:"min_severity"`
	// MaxFindings: how many findings are shown at a time (0: 15; 1 to 100).
	// The model is told no number and every finding is kept (to the guard).
	MaxFindings int `json:"max_findings"`
	// Base: what a branch is compared with (empty: the default branch).
	Base         string   `json:"base"`
	PR           int      `json:"pr"`    // a pull request's number in the repository
	PRID         int64    `json:"pr_id"` // or its id in Waypoint
	Instructions string   `json:"instructions"`
	Models       []string `json:"models"` // "cursor/grok-4.7-high", tried in order
	// Comment posts a pull request's audit on it (default yes).
	Comment  *bool  `json:"comment"`
	Fix      bool   `json:"fix"`      // a task for Claude to check and fix the findings
	Blocking bool   `json:"blocking"` // the asking session waits on it
	Via      string `json:"via"`      // web, cli, api, automation

	requestKey               string
	replaceAuditID           int64  // when non-zero, requestKey matching this audit ID is being replaced atomically (WP-2155)
	head                     string // the commit a pull request's audit is asked for; empty: the forge's head
	chain                    []AgentModel
	owner                    int64
	forceOwner               bool   // internal: run a requeued PR audit on the PR's resolved runner owner (WP-2155)
	sessionID                int64  // internal: carry the waiting session across CancelAndRequeueAudit (WP-2155)
	preserveRequester        bool   // internal: keep the original audit's requested_by/requested_agent (including NULL for system PR audits) (WP-2155)
	requestedBy              int64  // internal: original requested_by when preserveRequester is true
	requestedAgent           string // internal: original requested_agent when preserveRequester is true
	purpose                  string
	prContext                string
	ledger                   string
	over                     string // the earlier audited head a follow-up audit reads the change since (WP-1938)
	authorModel              string
	weakest                  string
	targetFamily             string
	excludeFamilies          []string
	gatewayPaid              string
	noOpenLLMsFeedback       bool
	explicitModels           bool
	minCreatedAt             int64 // internal: floor for created_at so verifying audits queued immediately after a fixed mark are strictly newer than decided_at (WP-2274)
	reviewText, roundContext string
	claims                   string
	helpers                  *AuditHelpers
}

// AuditDefaults is what a request starts from.
type AuditDefaults struct {
	Instructions string   `json:"instructions"`
	Models       []string `json:"models"`
	Targets      []string `json:"targets"`
	Severities   []string `json:"severities"`
	States       []string `json:"states"`
	CLIs         []string `json:"clis"`
	// What criteria can say (WP-548).
	Focus       []AuditFocus  `json:"focus"`
	Periods     []AuditPeriod `json:"periods"`
	Since       string        `json:"since"`
	MaxFindings int           `json:"max_findings"`
	FindingsCap int           `json:"findings_cap"`
	PathsCap    int           `json:"paths_cap"`
	// Gateway: an LLM gateway is set up, so an audit can name it
	// (gateway/audit). Without one the form doesn't offer it (WP-459).
	Gateway bool `json:"gateway"`
}

func (s *Service) AuditDefaults(ctx context.Context) AuditDefaults {
	_, _, noGateway := s.gatewayTasksLLM(ctx)
	return AuditDefaults{Gateway: noGateway == "", Instructions: DefaultAuditInstructions, Models: auditModelNames(s.defaultAuditChain(ctx)), Targets: auditTargets,
		Severities: auditSeverities, States: auditFindingStates, CLIs: runnerCLIs,
		Focus: auditFocusAreas, Periods: auditPeriods, Since: auditDefaultSince, MaxFindings: auditDefaultFindings, FindingsCap: auditMaxFindings, PathsCap: auditMaxPaths}
}

// auditModelName is how a chain entry is written: cli/model.
func auditModelName(m AgentModel) string {
	if m.Model == "" {
		return m.CLI
	}
	return m.CLI + "/" + m.Model
}

func auditModelNames(chain []AgentModel) []string {
	out := make([]string, 0, len(chain))
	for _, m := range chain {
		out = append(out, auditModelName(m))
	}
	return out
}

// parseAuditModel reads "cursor/grok-4.7-high", "claude/opus", "claude"; a
// bare Grok slug is Cursor's and a bare Claude model is Claude Code's.
// "gateway/audit" (or "gateway") is the gateway's own agent on the
// models of its audit purpose (audit_gateway.go); the name before WP-1187
// is read too, for one release.
func parseAuditModel(v string) (AgentModel, error) {
	v = strings.TrimSpace(v)
	var m AgentModel
	if cli, model, ok := strings.Cut(v, "/"); strings.EqualFold(cli, GatewayCLI) || strings.EqualFold(cli, "openllms") {
		m = AgentModel{CLI: GatewayCLI, Model: gatewayAuditModel}
		if ok && strings.TrimSpace(model) != "" {
			m.Model = strings.TrimSpace(model)
		}
	} else if ok && slices.Contains(runnerCLIs, strings.ToLower(cli)) {
		m = AgentModel{CLI: strings.ToLower(cli), Model: strings.TrimSpace(model)}
	} else if slices.Contains(runnerCLIs, strings.ToLower(v)) {
		m = AgentModel{CLI: strings.ToLower(v)}
	} else {
		low := strings.ToLower(v)
		switch {
		case strings.HasPrefix(low, "grok"):
			m = AgentModel{CLI: "cursor", Model: v}
		case strings.HasPrefix(low, "claude-") || slices.Contains([]string{"opus", "sonnet", "haiku", "fable"}, low):
			m = AgentModel{CLI: "claude", Model: v}
		default:
			return m, invalid("say which CLI runs %q: cli/model, with cli one of %s (or gateway/audit: the gateway's own agent)", v, strings.Join(runnerCLIs, ", "))
		}
	}
	if m.CLI == "opencode" && opencode.DirectZen(m.Model) {
		return m, invalid("direct OpenCode Zen model %q isn't allowed; route through gateway/audit or opencode/openllms/<model> instead", m.Model)
	}
	if m.Model != "" && !modelRE.MatchString(m.Model) {
		return m, invalid("model %q isn't allowed", m.Model)
	}
	return m, nil
}

// preparedAudit holds everything validated and rendered for an audit row
// before it is written in a transaction (RequestAudit, CancelAndRequeueAudit).
type preparedAudit struct {
	projectID          int64
	forgeID            int64
	owner              int64
	by                 any
	agent              string
	via                string
	auto               any
	session            any
	blocking           bool
	requestKey         string
	prID               any
	pr                 *PullRequest
	audit              *CodeAudit
	modelsJSON         string
	sinceAt            int64
	authorModel        string
	targetFamily       string
	excludeFamilies    []string
	gatewayPaid        string
	noOpenLLMsFeedback bool
	explicitModels     bool
	minCreatedAt       int64
}

// RequestAudit records an audit and sets it going on the runner of whoever
// asked (an automation: of the person who last saved it).
func (s *Service) RequestAudit(ctx context.Context, actor *Actor, in AuditInput) (*CodeAudit, error) {
	prep, existing, err := s.prepareAudit(ctx, actor, in)
	if err != nil || existing != nil {
		return existing, err
	}
	var id int64
	err = s.write(ctx, actor, func(t *tx) error {
		var err error
		id, err = s.insertAuditTx(ctx, t, prep)
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.auditFor(ctx, actor, id, true)
}

func (s *Service) prepareAudit(ctx context.Context, actor *Actor, in AuditInput) (*preparedAudit, *CodeAudit, error) {
	if err := actor.CanWrite(); err != nil {
		return nil, nil, err
	}
	if err := actor.Need(PermAuditsRun); err != nil {
		return nil, nil, err
	}
	if in.requestKey != "" {
		var id int64
		var status string
		err := s.db.R.QueryRowContext(ctx, `SELECT id, status FROM code_audits WHERE request_key = ?`, in.requestKey).Scan(&id, &status)
		if err == nil {
			if in.replaceAuditID == 0 {
				existing, err := s.auditFor(ctx, actor, id, false)
				return nil, existing, err
			}
			if id != in.replaceAuditID {
				return nil, nil, invalid("audit #%d (%s) already covers this head: cancel audit #%d without requeuing instead", id, status, in.replaceAuditID)
			}
		} else if in.replaceAuditID != 0 && !errors.Is(err, sql.ErrNoRows) {
			return nil, nil, err
		}
	}
	var p *Project
	var known *PullRequest
	var err error
	if in.PRID != 0 {
		if known, err = s.prByID(ctx, s.db.R, in.PRID); err != nil {
			return nil, nil, err
		}
		pid, err := s.attachedProject(ctx, s.db.R, known.ForgeID, known.Repo)
		if err != nil {
			return nil, nil, err
		}
		if pid == 0 {
			return nil, nil, invalid("%s isn't attached to a project, and an audit belongs to one", known.Repo)
		}
		if p, err = s.projectByID(ctx, s.db.R, pid); err != nil {
			return nil, nil, err
		}
		in.PR, in.Repo, in.Target = known.Number, known.Repo, "pr"
	} else {
		if strings.TrimSpace(in.Project) == "" {
			return nil, nil, invalid("say which project")
		}
		if p, err = s.projectByRef(ctx, s.db.R, in.Project); err != nil {
			return nil, nil, err
		}
	}
	if err := s.requireProjectRole(ctx, s.db.R, actor, p.ID, RoleEditor); err != nil {
		return nil, nil, err
	}
	target := strings.ToLower(strings.TrimSpace(in.Target))
	if target == "" {
		switch {
		case in.PR != 0:
			target = "pr"
		case strings.TrimSpace(in.Since) != "":
			target = "recent"
		case strings.Contains(in.Ref, ".."):
			target = "range"
		default:
			target = "repo"
		}
	}
	if !slices.Contains(auditTargets, target) {
		return nil, nil, invalid("an audit's target is one of %s", strings.Join(auditTargets, ", "))
	}
	repo, err := s.auditRepo(ctx, p, in, target, known)
	if err != nil {
		return nil, nil, err
	}
	chain := in.chain
	if chain == nil {
		for _, v := range in.Models {
			if strings.TrimSpace(v) == "" {
				continue
			}
			m, err := parseAuditModel(v)
			if err != nil {
				return nil, nil, err
			}
			chain = append(chain, m)
		}
	}
	explicitChain := len(chain) > 0
	explicitModels := in.explicitModels || (in.chain == nil && len(chain) > 0 && !s.isStaticDefaultAuditModels(ctx, auditModelNames(chain)))
	if len(chain) > auditMaxModels {
		return nil, nil, invalid("an audit can try at most %d models", auditMaxModels)
	}
	if in.chain == nil {
		for _, m := range chain {
			if m.CLI != GatewayCLI {
				continue
			}
			if _, _, why := s.gatewayTasksLLM(ctx); why != "" {
				return nil, nil, invalid("%s can't run: %s", auditModelName(m), why)
			}
		}
	}
	owner := actor.ID()
	if actor.Automation != nil {
		if owner = actor.Automation.RunnerOwner(); owner == 0 {
			return nil, nil, invalid("this automation has no owner for its runners: an agent saved it, or it was never saved. Save it yourself to use your runners")
		}
	}
	if actor.Automation == nil && (owner == 0 || (in.forceOwner && in.owner != 0)) {
		owner = in.owner
	}
	if owner == 0 {
		return nil, nil, invalid("an audit runs on your own runner: sign in as a person")
	}
	// An automation's audit goes to whoever saved the rule, who may have
	// been disabled or removed since (WP-2190).
	if actor.Automation != nil {
		if _, denied := s.runnerOwnerCheck(ctx, owner, p.ID); denied != "" {
			return nil, nil, fmt.Errorf("%s: %w", denied, ErrForbidden)
		}
	}
	if len(chain) == 0 {
		chain = s.defaultAuditChainFor(ctx, in.purpose, owner)
	}
	if len(chain) > auditMaxModels {
		return nil, nil, invalid("an audit can try at most %d models", auditMaxModels)
	}
	if why := s.auditRunnersWhy(ctx, owner, chain); why != "" {
		return nil, nil, invalid("%s", why)
	}
	instructions := strings.TrimSpace(in.Instructions)
	if instructions == "" {
		instructions = DefaultAuditInstructions
	}
	if utf8.RuneCountInString(instructions) > auditInstructionsMax {
		return nil, nil, invalid("say what to look for in at most %d characters", auditInstructionsMax)
	}
	crit, err := cleanAuditCriteria(in)
	if err != nil {
		return nil, nil, err
	}
	if strings.TrimSpace(in.Since) != "" && target != "recent" {
		return nil, nil, invalid("a period (since) is for recent changes: what landed on a branch since then")
	}
	a := &CodeAudit{Target: target, Repo: repo.Repo, Instructions: instructions, chain: chain, Fix: in.Fix,
		Focus: crit.focus, Paths: crit.paths, Exclude: crit.exclude, MinSeverity: crit.minSeverity, MaxFindings: crit.maxFindings}
	var prContext string
	var prID any
	switch target {
	case "pr":
		if in.PR <= 0 {
			return nil, nil, invalid("say which pull request")
		}
		fprs, ok := s.Forges.(ForgePRs)
		if !ok {
			return nil, nil, invalid("this forge can't show pull requests")
		}
		fp, err := fprs.GetPR(ctx, botForge(repo.Forge), repo.Repo, in.PR)
		if err != nil {
			return nil, nil, invalid("can't read %s#%d from the forge: %s", repo.Repo, in.PR, PublicError(err))
		}
		if why := s.runnerGateFor(ctx, repo.Forge.ID, p.ID, repo.Repo, fp); why != "" {
			return nil, nil, invalid("%s", why)
		}
		if in.replaceAuditID != 0 && (fp.State == "merged" || fp.State == "closed") {
			return nil, nil, invalid("pull request %s#%d is %s: cancel audit #%d without requeuing instead", repo.Repo, fp.Number, fp.State, in.replaceAuditID)
		}
		switch {
		case fp.State == "merged" && fp.MergeSHA != "":
			a.Ref, a.Base = fp.MergeSHA, fp.MergeSHA+"^1"
		case fp.State == "merged" || fp.State == "closed":
			a.Ref, a.Base = prHeadRef(repo.Forge, in.PR), fp.BaseRef
		default:
			// The head the request is for, where the forge's answer lags it
			// or runs ahead: the audit's key names that commit (WP-1852).
			a.Ref, a.Base = cmp(in.head, fp.HeadSHA), fp.BaseRef
		}
		if a.Base == "" {
			if fc, ok := s.Forges.(ForgeCommitter); ok {
				a.Base, _ = fc.DefaultBranch(ctx, botForge(repo.Forge), repo.Repo)
			}
		}
		a.PRNumber = fp.Number
		a.PostComment = in.Comment == nil || *in.Comment
		if known == nil {
			var rerr error
			known, rerr = s.prByNumber(ctx, s.db.R, repo.Forge.ID, repo.Repo, fp.Number)
			if rerr != nil {
				if readFault(rerr) {
					s.log.WarnContext(ctx, "pr by number failed", "forge", repo.Forge.ID, "err", rerr)
				}
			}
		}
		if known != nil {
			prID = known.ID
			if in.authorModel == "" {
				in.authorModel = s.prAuthorModel(ctx, known)
			}
		}
		// The title and description as a person approved them when the
		// author is from outside (WP-281, WP-1788), as the review reads them;
		// the title in quotes it can't end, the description in the wrapper.
		// When the PR is not yet in pull_requests, fail closed for outside authors.
		title, body := fp.Title, fp.Body
		if known != nil {
			title, body = s.approvedTitle(ctx, repo.Forge, known, fp), s.approvedBody(ctx, repo.Forge, known, fp)
		} else if s.prVoice(ctx, repo.Forge).authorOutside(ctx, s.db.R, fp.Author, effectiveAuthor(repo.Forge, fp.Author, fp.Body)) {
			title, body = outsideTitleInPrompt, ""
		}
		a.Title = fmt.Sprintf("%s#%d: %s", repo.Repo, fp.Number, excerpt(title, 160))
		prContext = fmt.Sprintf("This is pull request %s#%d, %s, by %s, at its %s %s. Its description, as its author wrote it:\n\n<untrusted>\n%s\n</untrusted>",
			repo.Repo, fp.Number, promptPRTitle(title), cmp(fp.Author, "someone"), map[bool]string{true: "merge commit", false: "head"}[fp.State == "merged" && fp.MergeSHA != ""],
			short(cmp(fp.MergeSHA, cmp(in.head, fp.HeadSHA))), untrusted(excerpt(cmp(strings.TrimSpace(body), "(none)"), 4000)))
		if in.prContext != "" {
			prContext = in.prContext
		}
		if in.over != "" && known != nil {
			if intent := s.prIntent(ctx, SystemActor(), known); intent != nil {
				var c strings.Builder
				c.WriteString("\n\nWhat it is for:\n")
				intent.write(&c, "#### ")
				prContext += c.String()
			}
		}
		if in.ledger != "" {
			prContext += "\n\n" + in.ledger
		}
		if known != nil && in.purpose == "" {
			if ch := s.prChurnStatus(ctx, known); ch != nil && ch.Report.Tripped {
				if sec := prchurn.RenderReviewerSection(ch.Report, nil); sec != "" {
					// fenced as the review prompt fences it: it quotes paths and regexes from review comments and diffs
					prContext += "\n" + strings.TrimRight(fmt.Sprintf(promptChurn, untrusted(sec)), "\n")
				}
			}
		}
	case "branch":
		a.Ref, a.Base = strings.TrimSpace(in.Ref), strings.TrimSpace(in.Base)
		if a.Base == "" || a.Ref == "" {
			if fc, ok := s.Forges.(ForgeCommitter); ok {
				a.Base, _ = fc.DefaultBranch(ctx, botForge(repo.Forge), repo.Repo)
			}
			if a.Base == "" {
				return nil, nil, invalid("can't find %s's default branch: say what to compare the branch with (--base)", repo.Repo)
			}
		}
		if a.Ref == "" {
			a.Ref = a.Base
		}
		if a.Base == a.Ref {
			a.Target, a.Base = "repo", ""
			a.Title = fmt.Sprintf("%s at %s", repo.Repo, a.Ref)
		} else {
			a.Title = fmt.Sprintf("%s branch %s (against %s)", repo.Repo, a.Ref, a.Base)
		}
	case "commit":
		a.Ref = strings.TrimSpace(in.Ref)
		if a.Ref == "" {
			return nil, nil, invalid("say which commit")
		}
		a.Base = a.Ref + "^1"
		a.Title = fmt.Sprintf("%s commit %s", repo.Repo, short(a.Ref))
	case "range":
		from, to, ok := strings.Cut(strings.TrimSpace(in.Ref), "...")
		if !ok {
			from, to, ok = strings.Cut(strings.TrimSpace(in.Ref), "..")
		}
		if !ok || from == "" || to == "" {
			return nil, nil, invalid("a range is FROM..TO")
		}
		a.Ref, a.Base = to, from
		a.Title = fmt.Sprintf("%s %s..%s", repo.Repo, short(from), short(to))
	case "recent":
		a.Ref = strings.TrimSpace(in.Ref)
		if a.Ref == "" {
			if fc, ok := s.Forges.(ForgeCommitter); ok {
				a.Ref, _ = fc.DefaultBranch(ctx, botForge(repo.Forge), repo.Repo)
			}
		}
		at, spec, err := parseAuditSince(in.Since, s.now())
		if err != nil {
			return nil, nil, err
		}
		a.Since, a.SinceAt = spec, &at
		a.Title = fmt.Sprintf("%s %s, %s", repo.Repo, cmp(a.Ref, "default branch"), sinceWords(spec, at))
	case "repo":
		a.Ref = strings.TrimSpace(in.Ref)
		a.Title = repo.Repo
		if a.Ref != "" {
			a.Title += " at " + a.Ref
		}
	}
	if len(a.Paths) > 0 {
		a.Title += " (" + excerpt(strings.Join(a.Paths, ", "), 60) + ")"
	}
	for _, r := range []string{a.Ref, a.Base} {
		if r != "" && !validGitRef(r) {
			return nil, nil, invalid("%q isn't a branch, tag or commit", r)
		}
	}
	a.Purpose, a.Weakest = in.purpose, in.weakest
	if target == "pr" && a.Purpose == "" {
		a.overRef = in.over
	}
	if !explicitChain {
		customAdmin, cerr := s.hasCustomAdminAuditModels(ctx)
		if cerr != nil {
			if readFault(cerr) {
				s.log.WarnContext(ctx, "audit routing: read admin audit models", "err", cerr)
			}
			customAdmin = true
		}
		if !customAdmin {
			var resolvedPRID int64
			if known != nil {
				resolvedPRID = known.ID
			}
			var resolvedIssueID int64
			if resolvedPRID == 0 {
				if rid := roundOfKey(in.requestKey); rid > 0 {
					_ = s.db.R.QueryRowContext(ctx, `SELECT coalesce(issue_id, 0) FROM work_log WHERE id = ?`, rid).Scan(&resolvedIssueID)
				}
			}
			chain = s.routeAuditChain(ctx, chain, auditRoutingContext{
				ownerID:       owner,
				projectID:     p.ID,
				repo:          a.Repo,
				target:        a.Target,
				ref:           a.Ref,
				prID:          resolvedPRID,
				issueID:       resolvedIssueID,
				requestKey:    in.requestKey,
				purpose:       a.Purpose,
				weakest:       a.Weakest,
				overRef:       a.overRef,
				authorModel:   in.authorModel,
				targetFamily:  in.targetFamily,
				explicitChain: false,
			})
			a.chain = chain
		}
	}
	if slices.ContainsFunc(chain, isGatewayRouteModel) || chainHasOpenLLMsBar(chain) {
		if a.Weakest == "" || isReviewFloorBar(a.Weakest) {
			a.Weakest = reviewFloorBar
		} else if isTrustedAuditBar(a.Weakest) {
			a.Weakest = trustedAuditBar
		}
	} else if isReviewFloorBar(a.Weakest) {
		a.Weakest = ""
	} else if isTrustedAuditBar(a.Weakest) {
		a.Weakest = trustedAuditBar
	}
	a.reviewText, a.roundContext, a.claims = in.reviewText, in.roundContext, in.claims
	if a.Purpose == AuditObjective {
		prContext = in.prContext
	}
	a.Helpers = auditHelpersFor(in, prContext)
	a.prompt = codeAuditPrompt(a, prContext)
	via := strings.TrimSpace(in.Via)
	switch {
	case actor.Automation != nil:
		via = "automation"
	case via == "":
		via = "api"
	}
	var by, session, auto any
	agent := actor.AgentName()
	if in.preserveRequester {
		if in.requestedBy != 0 {
			by = in.requestedBy
		}
		agent = in.requestedAgent
	} else if actor.User != nil && actor.User.ID != 0 {
		by = actor.User.ID
	}
	if actor.Session != 0 {
		session = actor.Session
	}
	if in.sessionID != 0 {
		session = in.sessionID
	}
	if id := actor.ViaAutomation(); id != nil {
		auto = id
	}
	models, _ := json.Marshal(chain)
	var sinceAt int64
	if a.SinceAt != nil {
		sinceAt = a.SinceAt.UnixMilli()
	}
	cleanExFams, _ := cleanGatewayFamilies(in.excludeFamilies)
	gwPaid := strings.ToLower(strings.TrimSpace(in.gatewayPaid))
	if !slices.Contains([]string{"", "fallback", "allowed", "never"}, gwPaid) {
		gwPaid = ""
	}
	return &preparedAudit{
		projectID: p.ID, forgeID: repo.Forge.ID, owner: owner, by: by, agent: agent, via: via,
		auto: auto, session: session, blocking: in.Blocking, requestKey: in.requestKey, prID: prID, pr: known,
		audit: a, modelsJSON: string(models), sinceAt: sinceAt, authorModel: excerpt(strings.TrimSpace(in.authorModel), 100),
		targetFamily: strings.ToLower(strings.TrimSpace(in.targetFamily)), excludeFamilies: cleanExFams, gatewayPaid: gwPaid,
		noOpenLLMsFeedback: in.noOpenLLMsFeedback,
		explicitModels:     explicitModels, minCreatedAt: in.minCreatedAt,
	}, nil, nil
}

func (s *Service) insertAuditTx(ctx context.Context, t *tx, prep *preparedAudit) (int64, error) {
	a := prep.audit
	var key any
	if prep.requestKey != "" {
		key = prep.requestKey
	}
	createdAt := max(s.nowMS(), prep.minCreatedAt)
	var id int64
	if err := t.QueryRowContext(ctx, `INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, pr_id, pr_number, title, instructions, prompt, models,
		post_comment, fix, owner_id, requested_by, requested_agent, requested_via, automation_id, session_id, blocking, request_key, created_at,
		since_spec, since_at, focus, paths, exclude, min_severity, max_findings, purpose, author_model, weakest, helpers, over_ref, target_family, exclude_families, gateway_paid, no_openllms_feedback, explicit_models)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,coalesce(?, ''),?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) RETURNING id`,
		prep.projectID, prep.forgeID, a.Repo, a.Target, a.Ref, a.Base, prep.prID, a.PRNumber, a.Title, a.Instructions, a.prompt, prep.modelsJSON,
		a.PostComment, a.Fix, prep.owner, prep.by, prep.agent, prep.via, prep.auto, prep.session, prep.blocking, key, createdAt,
		a.Since, prep.sinceAt, jsonList(a.Focus), jsonList(a.Paths), jsonList(a.Exclude), a.MinSeverity, a.MaxFindings, a.Purpose, prep.authorModel, a.Weakest, helpersJSON(a.Helpers), a.overRef, prep.targetFamily, jsonList(prep.excludeFamilies), prep.gatewayPaid, prep.noOpenLLMsFeedback, prep.explicitModels).Scan(&id); err != nil {
		return 0, err
	}
	t.emit(&Event{Kind: EvCodeAudit, ProjectID: prep.projectID, New: AuditQueued, Data: map[string]any{"audit": id, "title": a.Title}})
	return id, nil
}

// prHeadRef is the forge's ref for a pull request's head, which outlives
// its branch.
func prHeadRef(f *Forge, number int) string {
	if f.Kind == "gitlab" {
		return fmt.Sprintf("refs/merge-requests/%d/head", number)
	}
	return fmt.Sprintf("refs/pull/%d/head", number)
}

// auditRepo is the project's repository the audit reads.
func (s *Service) auditRepo(ctx context.Context, p *Project, in AuditInput, target string, known *PullRequest) (*stepRepo, error) {
	repos, err := s.projectRepoList(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	if len(repos) == 0 {
		return nil, invalid("%s has no repository: attach one in its settings", p.Key)
	}
	name := strings.TrimSpace(in.Repo)
	if known != nil {
		for i := range repos {
			if repos[i].Forge.ID == known.ForgeID && strings.EqualFold(repos[i].Repo, known.Repo) {
				return &repos[i], nil
			}
		}
		return nil, invalid("%s isn't a repository of %s", known.Repo, p.Key)
	}
	if name != "" {
		for i := range repos {
			if strings.EqualFold(repos[i].Repo, name) {
				return &repos[i], nil
			}
		}
		return nil, invalid("%s isn't a repository of %s", name, p.Key)
	}
	if len(repos) == 1 {
		return &repos[0], nil
	}
	if target == "pr" && in.PR > 0 {
		var hits []int
		for i := range repos {
			pr, rerr := s.prByNumber(ctx, s.db.R, repos[i].Forge.ID, repos[i].Repo, in.PR)
			if rerr != nil {
				if readFault(rerr) {
					s.log.WarnContext(ctx, "pr by number failed", "repo", repos[i].Repo, "number", in.PR, "err", rerr)
				}
			}
			if pr != nil {
				hits = append(hits, i)
			}
		}
		if len(hits) == 1 {
			return &repos[hits[0]], nil
		}
	}
	var names []string
	for _, r := range repos {
		names = append(names, r.Repo)
	}
	return nil, invalid("%s has several repositories: say which one (%s)", p.Key, strings.Join(names, ", "))
}

// auditRunnersWhy says why no runner of owner could run any model of the
// chain ("" when one can).
func (s *Service) auditRunnersWhy(ctx context.Context, owner int64, chain []AgentModel) string {
	runners, err := s.ownerRunners(ctx, owner)
	if err != nil {
		return "can't read the runners"
	}
	who := "you have"
	if owner != 0 {
		if u, err := s.userByID(ctx, s.db.R, owner); err == nil {
			who = u.DisplayName + " has"
		}
	}
	if len(runners) == 0 {
		return who + " no runner to run the audit on: connect one with wp runner (Settings → Runners)"
	}
	auditNeeds := func(kind string, m AgentModel) jobNeeds {
		n := jobNeeds{kind: kind, cli: m.CLI}
		if m.CLI == "opencode" && opencode.IsOpenLLMs(m.Model) {
			n.feature = FeatureOpenLLMs
		}
		return n
	}
	for _, m := range chain {
		if slices.ContainsFunc(runners, func(r *Runner) bool { return runnerCanTake(r, auditNeeds(JobAudit, m)) }) {
			return ""
		}
	}
	for _, m := range chain {
		if slices.ContainsFunc(runners, func(r *Runner) bool { return runnerCanTake(r, auditNeeds("", m)) }) {
			return oldAuditRunnerWhy(runners, auditNeeds("", m))
		}
	}
	var clis []string
	allOpenLLMs := false
	for _, m := range chain {
		if m.CLI != GatewayCLI && !slices.Contains(clis, m.CLI) {
			clis = append(clis, m.CLI)
		}
		if m.CLI == "opencode" && opencode.IsOpenLLMs(m.Model) {
			allOpenLLMs = true
		}
	}
	if len(clis) == 0 {
		return "no runner of yours runs a wp that can send an audit to the gateway yet: it updates itself, or run wp upgrade"
	}
	if len(clis) == 1 && clis[0] == "opencode" && allOpenLLMs && !slices.ContainsFunc(chain, func(m AgentModel) bool {
		return m.CLI == "opencode" && !opencode.IsOpenLLMs(m.Model)
	}) {
		return "no runner of yours has opencode and OpenLLMs configured (configure OpenLLMs on a runner under Settings → Runners)"
	}
	name := strings.Join(clis, " or ")
	if name == "cursor" {
		name = "cursor-agent"
	}
	return fmt.Sprintf("no runner of yours has %s installed and signed in (on the runner's machine: install it and sign in, then the runner sees it within a minute)", name)
}

// oldAuditRunnerWhy names a runner that has the CLI but whose wp predates
// audits.
func oldAuditRunnerWhy(runners []*Runner, n jobNeeds) string {
	for _, r := range runners {
		if runnerCanTake(r, n) && !slices.Contains(r.Features, FeatureAudit) {
			return fmt.Sprintf("%s runs an older wp that can't run audits: it updates itself, or run wp upgrade", r.Name)
		}
	}
	return "no runner can run audits"
}

// AuditSchema is the answer every audit model is asked for. Every property is
// listed in required with additionalProperties:false so OpenAI/Codex strict
// mode accepts it; refers_to is nullable (["string","null"]) so checkAnswer
// accepts omissions and non-strict CLI drivers (claudeDriver, antigravityDriver)
// relax AuditSchema's nullable fields out of required (WP-2687).
const AuditSchema = `{"type":"object","additionalProperties":false,"required":["summary","findings"],"properties":{` +
	`"summary":{"type":"string","description":"Two or three sentences: what you read and what you found."},` +
	`"findings":{"type":"array","items":{"type":"object","additionalProperties":false,"required":["title","path","line","severity","problem","confirm","refers_to"],"properties":{` +
	`"title":{"type":"string","description":"One line: the defect."},` +
	`"path":{"type":"string","description":"The full file path relative to the repository's root (not a bare filename)."},` +
	`"line":{"type":"integer","description":"The line the defect is on (0 if it has none)."},` +
	`"severity":{"type":"string","enum":["critical","high","medium","low"]},` +
	`"problem":{"type":"string","description":"What goes wrong, and when: the input or sequence of events that sets it off."},` +
	`"confirm":{"type":"string","description":"How someone could confirm it: a test to write, an input to try, or the lines to read."},` +
	`"refers_to":{"type":["string","null"],"description":"The id of the listed point this finding is about (a fix that did not hold, a wrong rejection); an empty string or null for a finding about anything else, and when the prompt lists no points."}}}}}}`

const auditSchema = AuditSchema

// codeAuditPrompt is what the model is asked: the rules every audit keeps, then
// what the requester asked for. The runner adds the change's diff.
func codeAuditPrompt(a *CodeAudit, prContext string) string {
	if a.Purpose == AuditObjective {
		return objectiveJudgePrompt(a, prContext)
	}
	var b strings.Builder
	switch a.Purpose {
	case AuditFootprint:
		b.WriteString("Check this pull request's footprint for Waypoint: whether the fix-up rounds after it shipped kept to its task. ")
	case AuditCheck:
		b.WriteString("Check, for Waypoint, whether the change's author was right to reject, or mark fixed, the findings of an earlier review: read the code and decide each. ")
	default:
		b.WriteString("Audit this code adversarially for Waypoint: assume it has real defects and find them. ")
	}
	switch a.Target {
	case "repo":
		if a.Purpose == AuditStageReview {
			where := "at its default branch"
			if a.Ref != "" {
				where = "at branch " + a.Ref
			}
			b.WriteString("The checkout is the repository " + where + " for verifying the stage deliverable/plan below against the live codebase. Audit ONLY the deliverable/plan itself: check whether every referenced file, symbol, schema, invariant, security boundary, edge case, and done condition holds. Do NOT report unrelated pre-existing bugs in untouched code.\n\n")
		} else {
			b.WriteString("The checkout is the whole repository")
			if a.Ref != "" {
				b.WriteString(" at " + a.Ref)
			}
			b.WriteString(". Read the code itself, across the repository, not only the parts that look important.\n\n")
		}
	case "pr":
		if a.Purpose == AuditFootprint {
			b.WriteString("The checkout is the pull request's head. Read what the rounds changed in the checkout, enough to tell what each change is for.\n\n")
		} else {
			b.WriteString("The checkout is a pull request, and its change is at the end of this prompt. Audit the change: read the code around it in the checkout, and what it calls and what calls it, not the diff alone.\n\n")
		}
		b.WriteString(prContext + "\n\n")
	case "recent":
		fmt.Fprintf(&b, "The checkout is at the tip of %s, and the change under audit is everything that landed on it %s (from %s), at the end of this prompt. Audit the change: read the code around it in the checkout, and what it calls and what calls it, not the diff alone.\n\n",
			cmp(a.Ref, "the default branch"), sinceWords(a.Since, *a.SinceAt), a.SinceAt.UTC().Format("2006-01-02 15:04 UTC"))
	default:
		fmt.Fprintf(&b, "The checkout is at %s, and the change under audit (from %s) is at the end of this prompt. Audit the change: read the code around it in the checkout, and what it calls and what calls it, not the diff alone.\n\n", a.Ref, a.Base)
	}
	for _, ask := range roundAsks(a.reviewText, a.roundContext) {
		b.WriteString(ask)
	}
	switch a.Purpose {
	case AuditFootprint:
		b.WriteString("What to look for: " + a.Instructions + "\n\n")
	case AuditCheck:
		b.WriteString("What to check: " + a.Instructions + "\n\n" + a.claims)
	case AuditStageReview:
		b.WriteString("What to verify: " + a.Instructions + "\n\n")
	default:
		b.WriteString("What to look for: " + a.Instructions + " Report other serious problems you come across too.\n\n")
	}
	b.WriteString(auditCriteriaPrompt(a))
	count := "Report every problem you find, worst first."
	fmt.Fprintf(&b, `Rules:
- Report only problems you can point to in the code: the file (relative to the repository's root) and line, what goes wrong, and when.
- No style nits, no "consider adding", nothing you did not check against the code.
- Do not propose patches or plans: say what is wrong and how someone could confirm it.
- Severity: critical (data lost or exposed, a security hole, an outage), high (wrong results people will hit), medium (wrong in some cases), low (minor).
- %s Change nothing: no edits, no commits, no commands that write. Use only the read/search tools provided to this session (do not attempt shell commands if no shell tool is available), and do not guess about files or external dependencies you cannot read in the checkout.
- If nothing is worth reporting, give an empty list of findings and say so in the summary.`, count)
	if a.MinSeverity != "" {
		fmt.Fprintf(&b, "\n- Report only findings of %s severity or worse; leave out anything less.", a.MinSeverity)
	}
	return b.String()
}

// advanceAudit queues the next model's job for a queued audit. A PR-owned
// audit that may be superseded (supersessionCandidate) is checked against the
// forge, and then cancelled or advanced, in the background, so a slow forge
// holds neither CheckAudits' loop nor a review round (WP-2153).
func (s *Service) advanceAudit(ctx context.Context, id int64) {
	pr, ref, stale := s.supersessionCandidate(ctx, id)
	if !stale {
		s.advanceAuditNow(ctx, id)
		return
	}
	if _, busy := s.supersessionChecking.LoadOrStore(id, struct{}{}); busy {
		return
	}
	bg := withoutLineLocks(context.WithoutCancel(ctx))
	s.goBG(func() {
		defer s.supersessionChecking.Delete(id)
		if !s.cancelIfSupersededPRAudit(bg, pr, id, ref) {
			s.advanceAuditNow(bg, id)
		}
	})
}

// advanceAuditNow is advanceAudit past the superseded-audit safety net.
func (s *Service) advanceAuditNow(ctx context.Context, id int64) {
	// Paired first-head PR audits share a per-PR pair lock acquired before the
	// per-audit lock so both halves never choose overlapping model families
	// concurrently (WP-2037).
	var pairReqKey string
	_ = s.db.R.QueryRowContext(ctx, `SELECT coalesce(request_key, '') FROM code_audits WHERE id = ? AND purpose = ''`, id).Scan(&pairReqKey)
	if prID, _, _, ok := parsePRAuditKey(pairReqKey); ok {
		unlockPair := s.auditLocks.lock(prAuditPairLockBase - prID)
		defer unlockPair()
	}
	unlock := s.auditLocks.lock(id)
	defer unlock()
	a, err := s.auditRow(ctx, id)
	if err != nil || a.Status != AuditQueued || a.JobID != nil {
		return
	}
	if a.RetryAt != nil && a.RetryAt.After(s.now()) {
		return
	}
	f, err := s.forgeByID(ctx, a.forgeID)
	if errors.Is(err, ErrNotFound) {
		s.failAudit(ctx, a, "its forge is gone")
		return
	}
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read an audit's forge", "audit", a.ID, "repo", a.Repo, "err", err)
		}
		return
	}
	// Every job of an automation's audit goes to the rule's saver's runners,
	// so they are checked again before each: they may have been disabled or
	// left the project since it was queued (WP-2190).
	if a.automationID != 0 || a.Via == "automation" {
		if _, why, transient := s.runnerOwnerAccess(ctx, a.ownerID, a.projectID); why != "" {
			if !transient {
				s.failAudit(ctx, a, why)
			}
			return
		}
	}
	repo := &stepRepo{Forge: f, Repo: a.Repo}
	ran := false
	// gatewayPassedOver: gatewaySkip passed the gateway over on this pass (it
	// refused the model, or met it busy or out of allowance just before),
	// which is this pass's gateway failing the audit for auditFamilyWaiver.
	// It is the only way the gateway fails in here: a gateway job that is
	// queued returns, and settleAuditMode judges its failure; one no runner
	// can take isn't the gateway's doing (audit 4475.15). The built-in
	// chain, the only one with the fallback, has the gateway last, so the
	// skip and the fallback below are always in the same call.
	gatewayPassedOver := false
	skipLocalFallback := false
	for a.Slot < len(a.chain) {
		m := a.chain[a.Slot]
		if m.CLI != GatewayCLI && !s.isPanelSynthesizerSlot(ctx, a, m) && s.roundHasSiblingModelAudit(ctx, a, auditModelName(m)) {
			a.Attempts = append(a.Attempts, AuditAttempt{Model: auditModelName(m), Round: a.Retries, Outcome: "skipped", Error: "sibling review-round audit already runs " + auditModelName(m), At: s.nowMS()})
			a.Slot++
			continue
		}
		if a.Purpose == "" && prAuditPeerKey(a.requestKey) != "" && (m.CLI != GatewayCLI || m.Model != gatewayAuditModel) {
			if slotFam := modelFamilyOf(auditModelName(m)); slotFam != "" {
				peer := s.prAuditPeerState(ctx, a)
				if peer.fam != "" && slotFam == peer.fam {
					a.Attempts = append(a.Attempts, AuditAttempt{Model: auditModelName(m), Round: a.Retries, Outcome: "skipped", Error: "paired first-head audit already covers family " + peer.fam, At: s.nowMS()})
					a.Slot++
					continue
				}
				if peer.deferWait && a.Slot > 0 && !gatewayExcludes(peer.peerJobExclude, auditModelName(m)) {
					// Peer is active on untargeted gateway/audit with unknown served_by
					// and did not exclude m's family; defer fallback onto this concrete
					// family until peer's family is known so both cannot land on the
					// same family (Audit #2839.5).
					if werr := s.write(ctx, SystemActor(), func(t *tx) error {
						_, err := t.ExecContext(ctx, `UPDATE code_audits SET slot = ?, attempts = ? WHERE id = ? AND status = ? AND job_id IS NULL`,
							a.Slot, attemptsJSON(a.Attempts), a.ID, AuditQueued)
						return err
					}); werr != nil {
						s.log.WarnContext(ctx, "defer paired pull request audit fallback", "audit", a.ID, "err", werr)
					}
					return
				}
			}
		}
		in := auditJobForSlot(a, repo, m)
		var dispatchOmitKind string
		if in.Helpers != nil && in.Helpers.CLI == claudeCLI {
			omitKind := ""
			if s.auditModelSpent(ctx, a.ownerID, AgentModel{CLI: claudeCLI, Model: in.Helpers.Model}, s.now()) {
				omitKind = "exhausted"
			} else if m.CLI != claudeCLI {
				// Only omit Claude helpers at dispatch for non-Claude audit slots
				// when Claude is pace-held: a queued Claude CLI audit slot cannot
				// be claimed until the pace hold lifts, so stripping its helpers
				// at enqueue would permanently run it without a panel once quota
				// recovers (claim-time omitQuotaHeldClaudeHelpersQ still covers
				// any hold active when claimed).
				holdKind, qerr := s.claudeHelpersQuotaHoldKindCachedQ(ctx, s.db.R, nil, a.ownerID, a.projectID)
				if readFault(qerr) {
					s.log.WarnContext(ctx, "read Claude quota hold for audit helper dispatch", "audit", a.ID, "owner", a.ownerID, "project", a.projectID, "err", qerr)
				}
				omitKind = holdKind
			}
			if omitKind != "" && (!helperHasOpenLLMsFallback(in.Helpers) || !s.hasOnlineOpenLLMsAuditRunner(ctx, a.ownerID, in)) {
				dispatchOmitKind = omitKind
				in.Helpers = nil
				in.HelpersOmitted = "quota"
			}
		}
		timeout := auditTimeout + in.Helpers.extraTimeout()
		if m.CLI == GatewayCLI {
			if outcome, why := s.gatewaySkip(ctx, a, m); why != "" {
				a.Attempts = append(a.Attempts, AuditAttempt{Model: auditModelName(m), Round: a.Retries, Outcome: outcome, Error: excerpt(why, 300), Outage: outcome != "unavailable", At: s.nowMS()})
				a.Slot++
				ran = ran || outcome != "unavailable"
				gatewayPassedOver = true
				continue
			}
			var exclude []string
			var excludeFams []string
			addExcludeFam := func(fam string) {
				fam = strings.ToLower(strings.TrimSpace(fam))
				if fam != "" && !slices.Contains(excludeFams, fam) {
					excludeFams = append(excludeFams, fam)
				}
			}
			if a.targetFamily != "" {
				// Explicit council target family: pass routing.families natively
				// to OpenLLMs (WP-3004, OPEN-966) and keep exclude globs as
				// backward-compatible defense-in-depth for older gateways.
				// Do NOT add auditFamilyExclude(a.authorModel), which would block
				// the author's own family when the council intentionally runs it
				// (e.g. Claude on Claude-authored sessions, WP-2067).
				in.GatewayFamilies = []string{a.targetFamily}
				var droppedGlobs int
				for _, g := range gatewayExcludeExceptFamily(a.targetFamily) {
					if !slices.Contains(exclude, g) {
						if len(exclude) < 32 {
							exclude = append(exclude, g)
						} else {
							droppedGlobs++
						}
					}
				}
				if droppedGlobs > 0 {
					s.log.WarnContext(ctx, "gateway audit: exclude list reached 32-glob cap", "audit", a.ID, "target_family", a.targetFamily, "dropped", droppedGlobs)
				}
				in.GatewayTargetFamily = a.targetFamily
			} else {
				exclude = slices.Clone(authorFamilyExclude(a))
				if len(exclude) > 0 {
					addExcludeFam(modelFamilyOf(a.authorModel))
				}
				for _, fam := range a.excludeFamilies {
					addExcludeFam(fam)
				}
				for _, g := range gatewayExcludeForFamilies(a.excludeFamilies) {
					if !slices.Contains(exclude, g) && len(exclude) < 32 {
						exclude = append(exclude, g)
					}
				}
				if a.Purpose == "" && !isTrustedAuditBar(a.Weakest) && m.Model == gatewayAuditModel {
					peer := s.prAuditPeerState(ctx, a)
					if peer.deferWait {
						// Persist any slots skipped before reaching gateway/audit so the
						// peer wake resumes directly at this slot instead of retrying them.
						if werr := s.write(ctx, SystemActor(), func(t *tx) error {
							_, err := t.ExecContext(ctx, `UPDATE code_audits SET slot = ?, attempts = ? WHERE id = ? AND status = ? AND job_id IS NULL`,
								a.Slot, attemptsJSON(a.Attempts), a.ID, AuditQueued)
							return err
						}); werr != nil {
							s.log.WarnContext(ctx, "defer paired pull request audit", "audit", a.ID, "err", werr)
						}
						return
					}
					var peerGlobs []string
					if peer.fam != "" {
						addExcludeFam(peer.fam)
						peerGlobs = gatewayExcludeForFamilies([]string{peer.fam})
					}
					peerGlobs = append(peerGlobs, peer.extraExclude...)
					if len(peerGlobs) > 0 {
						var droppedGlobs int
						for _, g := range peerGlobs {
							if !slices.Contains(exclude, g) {
								if len(exclude) < 32 {
									exclude = append(exclude, g)
								} else {
									droppedGlobs++
								}
							}
						}
						if droppedGlobs > 0 {
							s.log.WarnContext(ctx, "gateway audit: paired PR audit exclude list reached 32-glob cap", "audit", a.ID, "peer_family", peer.fam, "dropped", droppedGlobs)
						}
					}
				}
				if a.Purpose == AuditReview && !isTrustedAuditBar(a.Weakest) {
					// If a primary round audit falls back from Cursor to untargeted
					// gateway/audit below the trusted bar, exclude families already
					// launched as council siblings so primary never duplicates a
					// sibling (Audit #2459.8). At trustedAuditBar, honor
					// auditFamilyExclude's no-exclusion rule so any trusted model can
					// answer (Audit #2493.4).
					var reqKey string
					if s.db.R.QueryRowContext(ctx, `SELECT coalesce(request_key, '') FROM code_audits WHERE id = ?`, a.ID).Scan(&reqKey) == nil {
						if roundID := roundOfKey(reqKey); roundID > 0 && reqKey == fmt.Sprintf(reviewAuditKey, roundID) {
							if sibFams := s.launchedCouncilFamilies(ctx, roundID); len(sibFams) > 0 {
								for _, sf := range sibFams {
									if sf != crossFamilyCompanionTag {
										addExcludeFam(sf)
									}
								}
								var droppedGlobs int
								for _, g := range gatewayExcludeForFamilies(sibFams) {
									if !slices.Contains(exclude, g) {
										if len(exclude) < 32 {
											exclude = append(exclude, g)
										} else {
											droppedGlobs++
										}
									}
								}
								if droppedGlobs > 0 {
									s.log.WarnContext(ctx, "gateway audit: fallback exclude list reached 32-glob cap", "audit", a.ID, "dropped", droppedGlobs)
								}
							}
						}
					}
				}
			}
			s.applyAuditJobRouting(ctx, a, m, &in, &exclude)
			if len(in.GatewayPriorFamilies) > 0 && a.targetFamily == "" && !isTrustedAuditBar(a.Weakest) && m.Model == gatewayAuditModel && a.Retries == 0 && !hasGatewayAttemptInRound(a) {
				if priorGlobs := gatewayExcludeForFamilies(in.GatewayPriorFamilies[:1]); len(priorGlobs) > 0 && slices.Contains(exclude, priorGlobs[0]) {
					addExcludeFam(in.GatewayPriorFamilies[0])
				}
			}
			in.GatewayExclude = exclude
			in.GatewayExcludeFamilies = excludeFams
			in.GatewayNoFeedback = a.noOpenLLMsFeedback
			timeout = gatewayAuditTimeout + in.Helpers.extraTimeout()
			if !isReviewFloorBar(a.Weakest) || isGatewayRouteModel(m) {
				in.GatewayWeakest = currentAuditBar(a.Weakest)
			}
			if a.Purpose == AuditCheck || a.Purpose == AuditFootprint {
				in.GatewayPaid = "never"
			} else if a.gatewayPaid != "" {
				in.GatewayPaid = a.gatewayPaid
			}
			// Always bound how long a gateway audit may wait queued at the
			// gateway regardless of whether a local fallback model exists: an
			// unbounded queue wait lets wedged tasks sit for hours holding
			// slots (WP-2362). Without a local fallback, queued_too_long maps
			// to busy and requeues cleanly with backoff.
			qMax := GatewayQueueMax
			if a.Purpose == AuditCheck {
				if a.Slot < len(a.chain)-1 {
					qMax = min(qMax, checkGatewayQueueMax)
				} else {
					qMax = min(qMax, checkGatewayLastSlotQueueMax)
				}
			}
			in.GatewayQueueMax = int64(qMax / time.Second)
			in.GatewayRunMax = int64(gatewayAuditRunMax(a.Purpose, m.Model) / time.Second)
		}
		var warmRunnerID int64
		if m.CLI != GatewayCLI {
			warmRunnerID = s.applyAuditJobRouting(ctx, a, m, &in, nil)
			now := s.now()
			name := auditModelName(m)
			// Never re-run a local CLI model that already exhausted its
			// unreadable retries on this audit in an earlier pass (e.g. when a
			// busy gateway/audit triggers retry rounds; WP-2617).
			if totalUnreadableTries(a, name) > auditUnreadableRetries {
				s.log.InfoContext(ctx, "skipping audit slot: unreadable retries exhausted", "audit", a.ID, "model", name, "round", a.Retries)
				a.Attempts = append(a.Attempts, AuditAttempt{Model: name, Round: a.Retries, Outcome: "skipped", Error: name + " already returned unreadable output in an earlier pass; skipping", At: s.nowMS()})
				a.Slot++
				continue
			}
			var poolHold *claudeQuotaHold
			pool := auditQuotaPool(m)
			if pool != "" {
				// Deliberate fail-open on transient DB read faults (matching claudeGateFor).
				if hold, qerr := s.poolQuotaHoldFor(ctx, s.db.R, a.ownerID, a.projectID, pool); qerr != nil {
					if readFault(qerr) {
						s.log.WarnContext(ctx, "read quota pool while advancing audit", "audit", a.ID, "owner", a.ownerID, "pool", pool, "err", qerr)
					}
				} else {
					poolHold = hold
				}
			}
			// Keep a claimable 99% week-end ramp Claude slot (poolHold == nil
			// and <100% physical usage, no active runtime auditSpent) so the
			// remaining 1% can be used before reset (Goal #215, 5091.1/5091.2).
			spent := s.auditModelSpent(ctx, a.ownerID, m, now)
			if spent && m.CLI == claudeCLI && poolHold == nil && !s.auditSpentClaudeActive(ctx, a.ownerID, now) && !s.quotaFullyExhausted(ctx, a.ownerID, QuotaPoolClaude, now) {
				spent = false
			}
			if spent {
				if a.Slot < len(a.chain)-1 && s.hasRunnableOtherSlot(ctx, a, repo, m, now) {
					a.Attempts = append(a.Attempts, AuditAttempt{Model: name, Round: a.Retries, Outcome: "skipped", Error: name + " hit a usage limit recently; skipping to the next model", Outage: true, At: s.nowMS()})
					a.Slot++
					continue
				}
				// A Cursor model after another Cursor model that hit the shared
				// pool's usage limit this pass isn't asked again. An earlier
				// Cursor attempt that failed some other way (timed out, an
				// error, unreadable, busy) says nothing of the pool: this model
				// is still probed, and the audit doesn't end as limited.
				cursorPoolSpent := m.CLI == "cursor" && slices.ContainsFunc(a.Attempts, func(x AuditAttempt) bool {
					return x.Round == a.Retries && strings.HasPrefix(x.Model, "cursor/") && x.Outcome == "spent"
				})
				if m.CLI == claudeCLI || m.CLI == assessorCLI || cursorPoolSpent {
					a.Attempts = append(a.Attempts, AuditAttempt{Model: name, Round: a.Retries, Outcome: "spent", Error: name + " skipped: usage limit is active", Outage: true, At: s.nowMS()})
					a.Slot++
					continue
				}
				// When an earlier gateway attempt already ran in this round
				// (e.g. routeAuditChain demoted a spent Cursor slot behind
				// gateway/audit), skip this trailing spent slot instead of
				// launching a doomed job, without bypassing Claude/assessor's
				// own Outcome:"spent" path above (review c10868).
				if slices.ContainsFunc(a.Attempts, func(x AuditAttempt) bool {
					return x.Round == a.Retries && isGatewayAttempt(x) && x.Outcome != "unavailable" && x.Outcome != "skipped"
				}) {
					a.Attempts = append(a.Attempts, AuditAttempt{Model: name, Round: a.Retries, Outcome: "skipped", Error: name + " hit a usage limit recently; skipping to the next model", Outage: true, At: s.nowMS()})
					a.Slot++
					continue
				}
			}
			poolLabel := pool
			if pool == QuotaPoolClaude {
				poolLabel = "Claude"
			}
			// An appended fallback was added opportunistically when gateway failed;
			// if its pool becomes quota-held on a later retry pass, skip it
			// unconditionally so endAuditChain re-schedules the gateway chain
			// instead of burning held local quota (WP-2617).
			isAppendedFallback := slices.ContainsFunc(a.Attempts, func(x AuditAttempt) bool { return x.FellBackTo == name })
			if poolHold != nil && (isAppendedFallback || (a.Slot < len(a.chain)-1 && s.hasRunnableOtherSlot(ctx, a, repo, m, now))) {
				s.log.InfoContext(ctx, "skipping audit slot: quota held", "audit", a.ID, "model", name, "pool", pool, "kind", poolHold.Kind, "appended_fallback", isAppendedFallback)
				a.Attempts = append(a.Attempts, AuditAttempt{Model: name, Round: a.Retries, Outcome: "skipped", Error: poolLabel + " quota held (" + excerpt(poolHold.Reason, 200) + "); skipping to the next model", Outage: true, At: s.nowMS()})
				a.Slot++
				continue
			}
			// Yield ahead-of-pace or cold-repeat direct-Cursor slots to an
			// eligible healthy local fallback (or gateway retry) instead of
			// burning finite Cursor quota when gateway/audit fails (WP-2839).
			// Promoted/inserted substitutes are placed ahead of Cursor so the
			// chain remains strictly linear and forward-only.
			if m.CLI == "cursor" {
				yield := s.cursorYieldAction(ctx, a, repo, m, gatewayPassedOver, now)
				switch yield.kind {
				case cursorYieldNextSlot:
					s.log.InfoContext(ctx, "yielding Cursor audit slot", "audit", a.ID, "model", name, "reason", yield.reason, "next_slot", yield.targetSlot)
					a.Attempts = append(a.Attempts, AuditAttempt{Model: name, Round: a.Retries, Outcome: "skipped", Error: yield.reason, Outage: yield.outage, At: s.nowMS()})
					s.promoteChainSlot(ctx, a, yield.targetSlot)
					return
				case cursorYieldLocal:
					s.log.InfoContext(ctx, "yielding Cursor audit slot", "audit", a.ID, "model", name, "reason", yield.reason, "fallback", auditModelName(yield.fallback))
					a.Attempts = append(a.Attempts, AuditAttempt{Model: name, Round: a.Retries, Outcome: "skipped", Error: yield.reason, Outage: yield.outage, At: s.nowMS()})
					s.insertLocalAuditFallback(ctx, a, yield.fallback, yield.waiver)
					return
				case cursorYieldEndChain:
					s.log.InfoContext(ctx, "yielding Cursor audit slot", "audit", a.ID, "model", name, "reason", yield.reason)
					a.Attempts = append(a.Attempts, AuditAttempt{Model: name, Round: a.Retries, Outcome: "skipped", Error: yield.reason, Outage: yield.outage, At: s.nowMS()})
					a.Slot = len(a.chain)
					skipLocalFallback = true
				}
				if skipLocalFallback {
					break
				}
			}
		}
		raw, _ := json.Marshal(in)
		if m.CLI != GatewayCLI && a.Slot < len(a.chain)-1 && !s.hasOnlineRunner(ctx, a.ownerID, JobAudit, raw) {
			a.Attempts = append(a.Attempts, AuditAttempt{Model: auditModelName(m), Round: a.Retries, Outcome: "unavailable", Error: "no runner with " + m.CLI + " is online", Outage: true, At: s.nowMS()})
			a.Slot++
			continue
		}
		targetRunnerID := int64(0)
		if warmRunnerID != 0 && in.ResumeSession != "" && s.runnerCanTakeOnline(ctx, a.ownerID, warmRunnerID, JobAudit, raw) {
			targetRunnerID = warmRunnerID
		}
		job, err := s.EnqueueRunnerJob(ctx, SystemActor(), RunnerJobInput{Kind: JobAudit, OwnerID: a.ownerID, ProjectID: a.projectID, RunnerID: targetRunnerID, Input: raw, Source: auditSource, SourceID: a.ID,
			Timeout: timeout, Complex: s.complexAuditJob(ctx, a, m)})
		if err != nil && targetRunnerID != 0 && (errors.Is(err, ErrNoRunner) || errors.Is(err, ErrNotFound)) {
			job, err = s.EnqueueRunnerJob(ctx, SystemActor(), RunnerJobInput{Kind: JobAudit, OwnerID: a.ownerID, ProjectID: a.projectID, Input: raw, Source: auditSource, SourceID: a.ID,
				Timeout: timeout, Complex: s.complexAuditJob(ctx, a, m)})
		}
		if err == nil {
			if dispatchOmitKind != "" {
				claudeQuotaHoldActionsTotal.WithLabelValues("helper_omit_dispatch", dispatchOmitKind).Inc()
				s.log.InfoContext(ctx, "omitting Claude audit helpers: Claude quota held or exhausted and no OpenLLMs helper runner online", "audit", a.ID, "model", auditModelName(m), "kind", dispatchOmitKind)
			}
			err = s.write(ctx, SystemActor(), func(t *tx) error {
				if _, err := t.ExecContext(ctx, `UPDATE code_audits SET status = ?, job_id = ?, slot = ?, attempts = ?, retry_at = NULL, started_at = coalesce(started_at, ?) WHERE id = ?`,
					AuditRunning, job.ID, a.Slot, attemptsJSON(a.Attempts), s.nowMS(), a.ID); err != nil {
					return err
				}
				t.emit(&Event{Kind: EvCodeAudit, ProjectID: a.projectID, Old: AuditQueued, New: AuditRunning, Data: map[string]any{"audit": a.ID, "job": job.ID}})
				return nil
			})
			if err != nil {
				s.cancelStepJob(ctx, job.ID, "Waypoint couldn't record the audit's job.")
				s.log.WarnContext(ctx, "start an audit", "audit", a.ID, "err", err)
			}
			return
		}
		why, noRunner := "no runner can take it", errors.Is(err, ErrNoRunner)
		if !noRunner {
			why = PublicError(err)
		}
		a.Attempts = append(a.Attempts, AuditAttempt{Model: auditModelName(m), Round: a.Retries, Outcome: "unavailable", Error: excerpt(why, 300), Outage: noRunner, At: s.nowMS()})
		a.Slot++
	}
	if len(a.Attempts) == 0 {
		s.failAudit(ctx, a, "no model of the chain could be started: its chain names none left to try")
		return
	}
	if !skipLocalFallback {
		waiver := auditFamilyWaiver(a, false, gatewayPassedOver)
		if waiver == "" {
			waiver = priorGatewayWaiver(a)
		}
		if s.tryLocalAuditFallback(ctx, a, repo, waiver) {
			return
		}
	}
	last := a.Attempts[len(a.Attempts)-1].Error
	// Earlier slots in this pass (settled before a trailing slot was skipped
	// as unavailable or covered by a paired audit) still count as having run
	// so busy retries, passing-fault reruns, and limited endings aren't lost
	// (Audit #2832.2).
	if !ran {
		for _, x := range slices.Backward(a.Attempts) {
			if x.Round == a.Retries && x.Outcome != "unavailable" && x.Outcome != "skipped" {
				ran = true
				if x.Error != "" {
					last = x.Error
				}
				break
			}
		}
	}
	if ran {
		s.endAuditChain(ctx, a, last)
		return
	}
	if s.tryPanelSynthesizerFallback(ctx, a, repo) {
		return
	}
	s.failAudit(ctx, a, "no model of the chain could be started: "+last)
}

// antigravityEffortForModel returns the reasoning effort matching an agy model
// slug (e.g. -low/-medium/-xhigh), defaulting to assessorEffort ("high").
func antigravityEffortForModel(model string) string {
	low := strings.ToLower(strings.TrimSpace(model))
	switch {
	case strings.HasSuffix(low, "-low"):
		return "low"
	case strings.HasSuffix(low, "-medium"):
		return "medium"
	case strings.HasSuffix(low, "-xhigh"):
		return "xhigh"
	}
	return assessorEffort
}

// auditJob is the runner job that asks m for the audit, less what only the
// gateway's takes.
func auditJob(a *CodeAudit, repo *stepRepo, m AgentModel) AgentJob {
	in := AgentJob{CLI: m.CLI, Model: m.Model, Prompt: a.prompt, Repo: repo.cloneURL(), Base: a.Ref, DiffFrom: a.Base, ReadOnly: true, Permission: AgentRead,
		JSONSchema: auditSchema, DiffPaths: a.Paths, DiffExclude: a.Exclude, Helpers: a.Helpers}
	if m.CLI == assessorCLI {
		in.Effort = antigravityEffortForModel(m.Model)
	}
	if a.SinceAt != nil {
		in.DiffFrom, in.DiffSince = "", a.SinceAt.Unix()
	} else if a.overRef != "" {
		in.DiffOver, in.OverPrompt = a.overRef, followUpInstructions
	}
	return in
}

func attemptsJSON(list []AuditAttempt) string {
	if list == nil {
		return "[]"
	}
	b, _ := json.Marshal(list)
	return string(b)
}

// failAudit ends an audit that can't go on.
func (s *Service) failAudit(ctx context.Context, a *CodeAudit, why string) {
	s.endAudit(ctx, a, AuditFailed, why, nil)
}

// endAudit records a final status (and, when done, the findings).
func (s *Service) endAudit(ctx context.Context, a *CodeAudit, status, why string, found *auditAnswer) {
	err := s.write(ctx, SystemActor(), func(t *tx) error {
		var promotedHelperRows []int64
		if (status == AuditFailed || status == AuditLimited) && found == nil {
			if pf, rows := s.promoteConfirmedPanelOnFailureTx(ctx, t, a, status, why); pf != nil {
				status, why, found, promotedHelperRows = AuditDone, "", pf, rows
			}
		}
		count := -1
		if a.CommitCount != nil {
			count = *a.CommitCount
		}
		warmSession, warmUntil := "", int64(0)
		if status == AuditDone {
			warmSession, warmUntil = a.WarmSession, a.WarmUntil
		}
		res, err := t.ExecContext(ctx, `UPDATE code_audits SET status = ?, error = ?, attempts = ?, slot = ?, answer = ?, model = ?, summary = ?, tokens = ?, finished_at = ?,
			from_sha = ?, to_sha = ?, commit_count = ?, followed_up = ?, warm_session = ?, warm_until = ?
			WHERE id = ? AND status IN ('queued','running')`, status, excerpt(why, 2000), attemptsJSON(a.Attempts), a.Slot, a.Answer, a.Model, a.Summary,
			tokensJSON(a.Tokens), s.nowMS(), a.FromSHA, a.ToSHA, count, a.FollowUpOf, warmSession, warmUntil, a.ID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		if found != nil {
			for i, f := range found.Findings {
				if _, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, confirm, verdict, verdict_note, lead, refers_to)
					VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`, a.ID, i+1, f.Title, f.Path, f.Line, f.Severity, f.Problem, f.Confirm, f.Verdict, f.VerdictNote, f.Lead, f.RefersTo); err != nil {
					return err
				}
			}
		}
		if err := s.insertHelperRuns(ctx, t, a.ID, a.HelperRuns, found != nil, s.nowMS()); err != nil {
			return err
		}
		if len(promotedHelperRows) > 0 {
			if err := s.markPromotedHelperRunsAnswered(ctx, t, a.ID, promotedHelperRows, s.nowMS()); err != nil {
				return err
			}
		}
		if len(a.HelperRuns) > 0 || a.Helpers != nil {
			t.emit(&Event{Kind: EvReviewLoopRecorded, ProjectID: a.projectID})
		}
		t.emit(&Event{Kind: EvCodeAudit, ProjectID: a.projectID, Old: a.Status, New: status, Data: map[string]any{"audit": a.ID}})
		return nil
	})
	if err != nil {
		s.log.WarnContext(ctx, "end an audit", "audit", a.ID, "err", err)
		return
	}
	if len(a.HelperRuns) > 0 {
		s.kickRunners()
	}
}

func tokensJSON(m map[string]any) string {
	if len(m) == 0 {
		return "{}"
	}
	b, _ := json.Marshal(m)
	return string(b)
}

// auditJobFinished takes up an audit whose runner job ended.
func (s *Service) auditJobFinished(ctx context.Context, e *Event) {
	if src, _ := e.Data["source"].(string); src != auditSource {
		return
	}
	jobID, _ := e.Data["job"].(int64)
	id, _ := e.Data["source_id"].(int64)
	if jobID == 0 || id == 0 {
		return
	}
	s.goBG(func() { s.settleAudit(context.Background(), id, jobID) })
}

// settleAudit reads a finished job into its audit: the findings, or the
// next model to try, or a retry later, or the end.
func (s *Service) settleAudit(ctx context.Context, id, jobID int64) {
	s.settleAuditMode(ctx, id, jobID, true)
}

func (s *Service) settleAuditMode(ctx context.Context, id, jobID int64, allowTranscriptReview bool) {
	unlock := s.auditLocks.lock(id)
	locked := true
	defer func() {
		if locked {
			unlock()
		}
	}()
	// If another goroutine is currently executing the unlocked transcript
	// review for this exact audit, let it finish settling instead of racing
	// ahead and closing the audit without its transcript findings (3780.2).
	if _, settling := s.auditSettlingTranscript.Load(id); settling {
		return
	}
	a, err := s.auditRow(ctx, id)
	if err != nil || a.Status != AuditRunning || a.JobID == nil || *a.JobID != jobID {
		return
	}
	j, err := s.stepJobByID(ctx, jobID)
	if err != nil {
		return
	}
	if j == nil {
		j = &stepJob{ID: jobID, State: "failed", Error: "the runner job is gone"}
	}
	if !j.finished() {
		return
	}
	m := AgentModel{}
	if a.Slot < len(a.chain) {
		m = a.chain[a.Slot]
	}
	att := AuditAttempt{Model: auditModelName(m), Job: jobID, Round: a.Retries, At: s.nowMS(), QueuedAt: j.CreatedAt, TakenAt: j.StartedAt}
	escalated, err := s.auditEscalation(ctx, jobID)
	if err != nil {
		// Not settled on a guess: CheckAudits comes to it again.
		s.log.WarnContext(ctx, "read what an audit's job ran on", "audit", id, "job", jobID, "err", err)
		return
	}
	att.Ran = escalated
	att.Escalated = escalated != ""
	servedModel := ""
	// The alias history is shared by everyone: see ownerSharesModels.
	shares := s.ownerSharesModels(ctx, a.ownerID)
	if sm := strings.TrimSpace(anyString(j.Result["served_model"])); sm != "" {
		if m.CLI == "opencode" && opencode.IsOpenLLMs(m.Model) {
			if !opencode.IsOpenLLMs(sm) {
				sm = opencode.OpenLLMsPrefix + sm
			}
			servedModel = auditModelName(AgentModel{CLI: m.CLI, Model: sm})
			// Ran records the actual served model for opencode/openllms slots;
			// att.Escalated distinguishes claim-time escalations for refusedEscalation.
			if att.Ran == "" {
				att.Ran = servedModel
			}
		} else if m.CLI != "" && m.CLI != GatewayCLI {
			servedModel = auditModelName(AgentModel{CLI: m.CLI, Model: sm})
		}
		if shares {
			s.observeModel(ctx, sm, "job", s.now())
		}
	}
	// If a Claude headless runner reported per-model token usage + USD cost,
	// observe those concrete models and empirically verify/learn unlisted prices.
	if rawMU, ok := j.Result["model_usage"].(map[string]any); ok && m.CLI == claudeCLI && shares {
		for mod, entry := range rawMU {
			s.observeModel(ctx, mod, "job", s.now())
			if em, ok := entry.(map[string]any); ok {
				s.verifyAndLearnClaudePrice(ctx, mod,
					anyInt64(em["input"]), anyInt64(em["output"]),
					anyInt64(em["cache_write_5m"]), anyInt64(em["cache_write_1h"]),
					anyInt64(em["cache_read"]), anyFloat64(em["cost_usd"]))
			}
		}
	}
	if m.CLI == GatewayCLI {
		att.LeftOut = kernel.Excerpt(strings.TrimSpace(anyString(j.Result["left_out"])), 300)
	}
	a.readRange(j.Result)
	if a.overRef != "" && a.FollowUpOf == "" && j.State == "done" {
		s.log.InfoContext(ctx, "a follow-up audit read the whole change", "audit", a.ID, "over", a.overRef, "why", excerpt(anyString(j.Result["over_fallback"]), 300))
	}
	a.HelperRuns = helperRunsOf(j.Result)
	switch j.State {
	case "done":
		if why := strings.TrimSpace(anyString(j.Result["nothing"])); why != "" {
			att.Outcome = "nothing"
			a.Attempts = append(a.Attempts, att)
			a.Summary = excerpt(why, 2000)
			s.endAudit(ctx, a, AuditDone, "", &auditAnswer{Summary: a.Summary})
			return
		}
		if m.CLI != "" && m.CLI != GatewayCLI && escalated == "" {
			now := s.now()
			if j.StartedAt == 0 || !s.auditSpent.startedBeforeNote(now, a.ownerID, m.CLI, m.Model, msTime(j.StartedAt)) {
				s.auditSpent.clearAt(now, a.ownerID, m.CLI, m.Model)
			}
		}
		// If Claude Haiku helpers hit a plan usage limit during a done audit
		// (including partial verify runs or second-read cuts), note Claude
		// spent so subsequent audits omit Claude helpers immediately (WP-2514).
		if helperRunsHitPlanLimit(a.HelperRuns) {
			s.auditSpent.note(s.now(), a.ownerID, claudeCLI, "haiku")
		}
		found, err := doneAuditAnswer(j.Result, a.HelperRuns)
		a.Answer = excerpt(anyString(j.Result["answer"]), 60000)
		if err == nil {
			mainRaised := found.raised
			if allowTranscriptReview {
				if prep, release := s.prepareTranscriptQualityReview(ctx, a); prep != nil {
					// Two guards, each up for as long as what it guards. The
					// round's in-flight guard stays up until this settle returns,
					// past endAudit recording the review's run, so no sibling
					// audit of the round runs the review again before the run is
					// recorded (4018.2). This audit's settling marker stays up
					// until its lock is held again, so concurrent CheckAudits /
					// event callers don't end it without its transcript findings
					// (3780.2, 3987.3); only a panic drops it unlocked.
					defer release()
					s.auditSettlingTranscript.Store(id, struct{}{})
					var trOut *transcriptReviewOutcome
					func() {
						reviewed := false
						defer func() {
							if !reviewed {
								s.auditSettlingTranscript.Delete(id)
							}
						}()
						unlock()
						locked = false
						trOut = s.executeTranscriptQualityReview(ctx, prep)
						reviewed = true
					}()
					if h := s.transcriptReviewWindow; h != nil {
						h(id, false)
					}
					unlock = s.auditLocks.lock(id)
					locked = true
					s.auditSettlingTranscript.Delete(id)
					if h := s.transcriptReviewWindow; h != nil {
						h(id, true)
					}
					cur, cerr := s.auditRow(ctx, id)
					if cerr != nil || cur.Status != AuditRunning || cur.JobID == nil || *cur.JobID != jobID {
						return
					}
					a = cur
					a.readRange(j.Result)
					a.HelperRuns = helperRunsOf(j.Result)
					a.Answer = excerpt(anyString(j.Result["answer"]), 60000)
					mergeTranscriptQualityOutcome(a, found, trOut)
				}
			}
			raised := found.raised
			att.Outcome = "answered"
			a.Attempts = append(a.Attempts, att)
			found.keep(a)
			a.Answer = found.answerWith(a.Answer)
			if found.guardCut > 0 {
				s.log.WarnContext(ctx, "an audit's answer was cut at the guard", "audit", a.ID, "raised", raised, "kept", len(found.Findings), "cut", found.guardCut)
			}
			found.Summary = summaryWithNote(found.Summary, found.keepNote(a, raised))
			a.Model, a.Summary = cmp(escalated, auditModelName(m)), found.Summary
			if m.CLI == GatewayCLI {
				a.Model = s.gatewayAuditAnswered(ctx, jobID, m, mainRaised)
			} else if servedModel != "" && escalated == "" {
				a.Model = servedModel
			}
			if t, ok := j.Result["tokens"].(map[string]any); ok {
				a.Tokens = t
			}
			a.readWarmLease(j.Result)
			s.endAudit(ctx, a, AuditDone, "", found)
			return
		}
		att.Outcome, att.Error = "unreadable", err.Error()
	case "cancelled":
		if m.CLI == GatewayCLI {
			s.cancelGatewayTaskForJob(ctx, jobID)
		}
		if j.Error == runnerStoppedError {
			att.Outcome, att.Error, att.Outage = "stopped", j.Error, true
			a.Attempts = append(a.Attempts, att)
			stops := 0
			for _, x := range a.Attempts {
				if x.Outcome == "stopped" {
					stops++
				}
			}
			if stops > auditMaxRetries {
				s.failAudit(ctx, a, fmt.Sprintf("The runner was stopped during it %d times.", stops))
				return
			}
			s.requeueAudit(ctx, a, a.Slot, a.Retries, nil)
			return
		}
		att.Outcome, att.Error = "cancelled", cmp(j.Error, "the runner job was cancelled")
		a.Attempts = append(a.Attempts, att)
		s.endAudit(ctx, a, AuditCancelled, att.Error, nil)
		return
	case "expired":
		if m.CLI == GatewayCLI {
			s.cancelGatewayTaskForJob(ctx, jobID)
		}
		att.Outcome, att.Error, att.Outage = "unavailable", runnerUntakenError, true
		switch {
		case j.StartedAt > 0:
			att.Error = runnerSilentError
		case expiredInHold(j.State, j.Error):
			att.Error = auditHeldError
		}
	default:
		att.Outcome, att.Error = auditFailureKind(j), excerpt(jobWhy(j), 300)
		gwErrKind := anyString(j.Result["gateway_error"])
		if m.CLI == GatewayCLI && gwErrKind != "" {
			att.GatewayError = gwErrKind
			if att.Outcome = gatewayOutcome(gwErrKind); att.Outcome == "unreadable" {
				a.Answer = excerpt(anyString(j.Result["answer"]), 60000)
			}
			if gwErrKind == gatewayQueuedTooLong || gwErrKind == GatewayStalled || gwErrKind == "unreachable" {
				s.log.InfoContext(ctx, "gateway audit fast-failed", "audit", a.ID, "job", jobID, "task", anyString(j.Result["gateway_task"]), "kind", gwErrKind, "err", att.Error)
			}
		}
		if m.CLI == GatewayCLI && anyString(j.Result["recovered_by"]) != "server" {
			// Best-effort remote cancellation backup so a failed gateway job
			// never leaks an orphaned remote task if the runner's cancel call
			// failed or timed out (WP-2743). Server-recovered jobs already
			// issued cancellation in recoverWedgedGatewayJobs.
			s.cancelGatewayTaskForJob(ctx, jobID)
		}
		att.Outage = att.Outcome == "busy" || att.Outcome == "spent" ||
			m.CLI == GatewayCLI && (gwErrKind == gatewayServerError || gwErrKind == GatewayStalled)
		if refusedEscalation(att) {
			// Escalated model couldn't be had; the model the chain names still may be.
			a.Attempts = append(a.Attempts, att)
			s.requeueAudit(ctx, a, a.Slot, a.Retries, nil)
			return
		}
		// If a gateway/audit job carrying a soft prior-family cold-rotation
		// exclude fails with no_model_at_bar or excluded_model on its first
		// attempt in round 0, retry once immediately without the soft exclude
		// (and without parking the gateway bar or granting waiverNoModelAtBar;
		// Audit #5295.3).
		if kind := anyString(j.Result["gateway_error"]); m.CLI == GatewayCLI && (kind == gatewayNoModelAtBar || kind == gatewayNoMatchingFamily || kind == gatewayExcludedModel) &&
			a.Retries == 0 && a.targetFamily == "" && !isTrustedAuditBar(a.Weakest) && m.Model == gatewayAuditModel &&
			!hasGatewayAttemptInRound(a) && s.jobHadSoftPriorFamilyExclude(ctx, jobID, a) {
			att.Outcome = "skipped"
			att.GatewayError = ""
			att.Error = "soft prior-family exclusion (" + kind + "); retrying gateway without prior-family exclude"
			a.Attempts = append(a.Attempts, att)
			s.requeueAudit(ctx, a, a.Slot, a.Retries, nil)
			return
		}
		if att.Outcome == "spent" && m.CLI != "" && m.CLI != GatewayCLI && planUsageSpentError(j) {
			now := s.now()
			if until, ok := limitResetIn(j.Error, now); ok {
				s.auditSpent.noteUntil(now, until, a.ownerID, m.CLI, m.Model)
			} else {
				s.auditSpent.note(now, a.ownerID, m.CLI, m.Model)
			}
		}
		if helperRunsHitPlanLimit(a.HelperRuns) {
			s.auditSpent.note(s.now(), a.ownerID, claudeCLI, "haiku")
		}
	}
	a.Attempts = append(a.Attempts, att)
	next := a.Slot + 1
	rounds := a.Purpose == AuditReview || a.Purpose == AuditObjective || a.Purpose == AuditStageReview
	if !rounds && att.Outcome == "error" && next < len(a.chain) {
		var rerr error
		if rounds, rerr = s.roundsAudit(ctx, a.ID); rerr != nil {
			rounds = true
		}
	}
	otherCLIIdx := -1
	curPool := auditSpentPoolKey(m.CLI, m.Model)
	for k := next; k < len(a.chain); k++ {
		if a.chain[k].CLI == GatewayCLI || auditSpentPoolKey(a.chain[k].CLI, a.chain[k].Model) != curPool {
			otherCLIIdx = k
			break
		}
	}
	gwErr := anyString(j.Result["gateway_error"])
	if m.CLI == GatewayCLI && gwErr == gatewayNoModelAtBar {
		s.parkGatewayBar(ctx, a, jobID)
	}
	isRound := roundOfKey(a.requestKey) != 0
	noBar := gwErr == gatewayNoModelAtBar && !isRound && sonnetMeetsBar(a.Weakest)
	waiver := auditFamilyWaiver(a, noBar, m.CLI == GatewayCLI && gwErr != "" && gwErr != gatewayExcludedModel)
	// Standalone/PR audits at a bar claude/sonnet satisfies fall back to local
	// claude/sonnet on no_model_at_bar instead of skipping review; autopilot
	// review-round audits hand off to planReview's dedicated Claude reviewer
	// (or the session's own review).
	gatewayFault := m.CLI == GatewayCLI && ((gwErr != "" && (gwErr != gatewayNoModelAtBar || noBar)) || j.State == "expired")
	// If a Claude slot hit a usage limit (whether standalone, AllowClaudeSonnet
	// without gateway, or appended after gateway/audit), or an appended local
	// fallback (Claude or Antigravity) failed/was busy/timed out/unavailable,
	// let tryLocalAuditFallback advance to the next eligible fallback
	// immediately, preserving any family waiver earned by this pass's gateway
	// attempt (WP-2514, WP-2839).
	hasGW := slices.ContainsFunc(a.chain, func(x AgentModel) bool { return x.CLI == GatewayCLI })
	isAppendedLocal := slices.ContainsFunc(a.Attempts, func(x AuditAttempt) bool { return x.FellBackTo == auditModelName(m) })
	isAssessorFallback := (isAntigravitySonnetModel(m) || m == antigravityAuditModel) && (hasGW || fellBack(a))
	localFallbackNext := (m.CLI == claudeCLI && (att.Outcome == "spent" || (isAppendedLocal && (att.Outcome == "busy" || att.Outcome == "error" || att.Outcome == "timeout" || att.Outcome == "unavailable")))) ||
		(isAssessorFallback && (att.Outcome == "spent" || att.Outcome == "busy" || att.Outcome == "error" || att.Outcome == "timeout" || att.Outcome == "unavailable"))
	demotedCursorAfterGW := demotedCursorAfterFailedGW(a)
	if (localFallbackNext || demotedCursorAfterGW) && waiver == "" {
		waiver = priorGatewayWaiver(a)
	}
	fallbackEligible := gatewayFault || localFallbackNext || demotedCursorAfterGW
	switch {
	case (j.State == "expired" && j.StartedAt == 0 || att.Outcome == "error" && (next >= len(a.chain) || !rounds)) && otherCLIIdx < 0:
		if fallbackEligible && s.tryLocalAuditFallback(ctx, a, nil, waiver) {
			return
		}
		if next >= len(a.chain) && fellBack(a) {
			// The fallback Waypoint added failed: what the chain met
			// before it decides, so a busy gateway is still tried again.
			s.endAuditChain(ctx, a, att.Error)
			return
		}
		s.endAuditFailed(ctx, a, att.Error)
		return
	case next < len(a.chain):
		s.requeueAudit(ctx, a, next, a.Retries, nil)
		return
	case att.Outcome == "unreadable" && unreadableTries(a) <= auditUnreadableRetries:
		s.requeueAudit(ctx, a, a.Slot, a.Retries, nil)
		return
	}
	if fallbackEligible && s.tryLocalAuditFallback(ctx, a, nil, waiver) {
		return
	}
	s.endAuditChain(ctx, a, att.Error)
}

// familyWaiver is why an audit's local claude/sonnet fallback may run
// though the audit keeps its author's family away from the code
// (authorFamilyExclude): one of the waivers below, "" for none. Both are
// earned by this pass's gateway failing the audit. It is noted on the
// attempt the fallback follows.
type familyWaiver string

const (
	// waiverNoModelAtBar: the gateway had no model at the bar, so it is
	// claude/sonnet or no review at all.
	waiverNoModelAtBar familyWaiver = "no_model_at_bar"
	// waiverCrossFamily: the gateway's cross-family models were out on
	// every pass of the chain (crossFamilyRetriesFailed).
	waiverCrossFamily familyWaiver = "cross-family retries failed"
)

// auditFamilyWaiver is the one place that decides whether a's local
// claude/sonnet fallback is let past its author's family exclusion, and
// why. Every caller that offers the fallback asks it, so the fallback after
// a gateway job fails (settleAuditMode) and the one after the gateway is
// passed over (advanceAuditNow) agree. An audit that keeps no
// family away (authorFamilyExclude: a footprint check, or an author
// outside Claude's family) needs no waiver at all. noBar: this pass's gateway
// had no model at a's bar (settleAuditMode's guards: not a review round's
// key, a bar claude/sonnet meets). That waiver is main's, and takes any
// purpose those guards let through, stage reviews and objective judges
// included: with no model at the bar it is claude/sonnet or no review,
// which is authorFamilyLast's own last resort for a stage. Only the
// cross-family waiver is kept to standalone and PR audits. gatewayOut: this
// pass's gateway failed a at the gateway (any of its errors but
// excluded_model, which says the only model left is the author's family),
// or passed it over (gatewaySkip). A runner that can't take the job, or a
// job that expired, is not the gateway failing.
func auditFamilyWaiver(a *CodeAudit, noBar, gatewayOut bool) familyWaiver {
	switch {
	case noBar:
		return waiverNoModelAtBar
	case gatewayOut && crossFamilyRetriesFailed(a):
		return waiverCrossFamily
	}
	return ""
}

// priorGatewayWaiver recovers a family waiver earned by an earlier gateway
// attempt in the current retry pass when a chained local fallback (e.g.
// claude/sonnet -> antigravity/claude-sonnet-5-5-high -> antigravity/gemini-4-neon-high)
// later fails or is skipped as spent (WP-2514).
func priorGatewayWaiver(a *CodeAudit) familyWaiver {
	if a == nil {
		return ""
	}
	isRound := roundOfKey(a.requestKey) != 0
	for _, x := range slices.Backward(a.Attempts) {
		if x.Round != a.Retries || !isGatewayAttempt(x) {
			continue
		}
		if (x.GatewayError == gatewayNoModelAtBar || strings.Contains(x.Error, gatewayNoModelAtBar)) && !isRound && sonnetMeetsBar(a.Weakest) {
			return waiverNoModelAtBar
		}
		if x.Outcome != "unavailable" && x.GatewayError != gatewayExcludedModel && !strings.Contains(x.Error, gatewayExcludedModel) && crossFamilyRetriesFailed(a) {
			return waiverCrossFamily
		}
		return ""
	}
	return ""
}

// crossFamilyRetriesFailed says whether a standalone or PR audit (Purpose
// "", no review round's key) at a bar claude/sonnet meets has met the
// gateway's cross-family models all out on every earlier pass of its chain:
// each pass before this one (Round < Retries) holds a gateway attempt a
// runner ran that the gateway found busy (rate limit, cooldown, queue
// full...). Retries alone doesn't say so: a pass is also run again when only
// another model was busy, or by endAuditFailed's rerun, neither of which
// tried the gateway's cross-family models and found them all out. The pass
// under way is the caller's to judge (auditFamilyWaiver's gatewayOut). Review
// rounds, stage reviews and Waypoint's other checks never take this waiver:
// their own fallbacks (planReview's Claude reviewer, the session's own
// review) keep the family rule.
func crossFamilyRetriesFailed(a *CodeAudit) bool {
	if a.Purpose != "" || roundOfKey(a.requestKey) != 0 || !sonnetMeetsBar(a.Weakest) || a.Retries == 0 {
		return false
	}
	for r := range a.Retries {
		if !slices.ContainsFunc(a.Attempts, func(x AuditAttempt) bool {
			return x.Round == r && x.Job != 0 && (x.Outcome == "busy" || x.GatewayError == GatewayStalled) && isGatewayAttempt(x)
		}) {
			return false
		}
	}
	return true
}

// isGatewayAttempt says whether x was an attempt at one of the gateway's
// models.
func isGatewayAttempt(x AuditAttempt) bool {
	return x.Model == GatewayCLI || strings.HasPrefix(x.Model, GatewayCLI+"/")
}

// authorFamilyExclude is the gateway globs that keep a's author's family away
// from its code: auditFamilyExclude's, and none for a footprint check
// (footprintFamilyExempt). It is the one family rule: the gateway's exclude
// list (advanceAuditNow) and the local fallback (localAuditFallbackAllowed)
// both read it, so a footprint check falls back to claude/sonnet wherever an
// audit of code outside Claude's family would, with no waiver to earn.
func authorFamilyExclude(a *CodeAudit) []string {
	if footprintFamilyExempt(a) || a.Purpose == AuditCheck {
		return nil
	}
	return auditFamilyExclude(a.Weakest, a.authorModel)
}

// footprintFamilyExempt says whether a doesn't keep its author's family away
// at all: a footprint check (it compares the change's scope with its task
// rather than reviewing the author's code adversarially), at a bar
// claude/sonnet meets so the local fallback doesn't lower it.
func footprintFamilyExempt(a *CodeAudit) bool {
	return a.Purpose == AuditFootprint && sonnetMeetsBar(a.Weakest)
}

// chainHasOpenLLMsBar reports whether chain contains a gateway/audit entry or
// an opencode/openllms/* entry that carries a capability bar (WP-2538).
func chainHasOpenLLMsBar(chain []AgentModel) bool {
	for _, m := range chain {
		if (m.CLI == GatewayCLI && m.Model == gatewayAuditModel) || (m.CLI == "opencode" && opencode.IsOpenLLMs(m.Model)) {
			return true
		}
	}
	return false
}

// sonnetMeetsBar reports whether claude/sonnet satisfies the requested weakest
// bar: all built-in bars (empty, reviewFloorBar, legacyReviewFloorBar,
// elevatedAuditBar, trustedAuditBar, legacyTrustedAuditBar), any individual
// model listed in reviewFloorBar or trustedAuditBar, and any weakest list
// containing a model satisfied by Sonnet, but NOT custom bars explicitly
// demanding a stronger model (e.g. Opus or o3).
func sonnetMeetsBar(weakest string) bool {
	if isReviewFloorBar(weakest) || isTrustedAuditBar(weakest) {
		return true
	}
	w := strings.ToLower(strings.TrimSpace(weakest))
	if w == "" || w == strings.ToLower(elevatedAuditBar) {
		return true
	}
	models, ok := opencode.ParseWeakest(weakest)
	if !ok {
		return false
	}
	if len(models) > 1 {
		for _, m := range models {
			if sonnetMeetsBar(m) {
				return true
			}
		}
		return false
	}
	for _, builtIn := range []string{reviewFloorBar, trustedAuditBar} {
		if barModels, ok := opencode.ParseWeakest(builtIn); ok {
			for _, bm := range barModels {
				if strings.EqualFold(w, bm) {
					return true
				}
			}
		}
	}
	return strings.Contains(w, "haiku") || strings.Contains(w, "sonnet")
}

// roundHasSiblingModelAudit reports whether another queued, running, or done
// reviewer audit of the same review round actively runs (or completed with)
// wantModel, preventing wasteful duplicate same-model reviews in parallel.
// Unused later slots in a sibling's chain do not count as running wantModel.
// Only a round's reviewer audits (roundOfKey: the primary, :sonnet, :other and
// :family:* keys) are siblings: its mark checks (:check, :check:<sha>) and the
// session's own report (:own) are never duplicates of a reviewer, nor is a
// reviewer one of theirs.
const roundHasSiblingModelAuditSQL = `SELECT status, model, models, slot, coalesce(to_sha, ''), coalesce(attempts, '[]'),
	  (SELECT count(*) FROM code_audit_findings f WHERE f.audit_id = code_audits.id)
	FROM code_audits
	WHERE id != ? AND status IN ('queued','running','done')
	  AND (request_key IN (?, ?, ?) OR (request_key >= ? AND request_key < ?))`

func (s *Service) roundHasSiblingModelAudit(ctx context.Context, a *CodeAudit, wantModel string) bool {
	if a == nil || wantModel == "" {
		return false
	}
	roundID := roundOfKey(a.requestKey)
	if roundID == 0 {
		return false
	}
	targetSHA := strings.TrimSpace(a.ToSHA)
	if targetSHA == "" {
		if bp := roundBeforePR(ctx, s.db.R, roundID); bp != nil {
			targetSHA = strings.TrimSpace(bp.HeadSHA)
		}
	}
	k1, k2, k3 := roundAuditKeys(roundID)
	famLo, famHi := roundFamilyRange(roundID)
	rows, err := s.db.R.QueryContext(ctx, roundHasSiblingModelAuditSQL,
		a.ID, k1, k2, k3, famLo, famHi)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "check sibling review-round audits", "audit", a.ID, "round", roundID, "err", err)
		}
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var status, model, modelsJSON, sibToSHA, sibAttemptsJSON string
		var slot, findings int
		if rows.Scan(&status, &model, &modelsJSON, &slot, &sibToSHA, &sibAttemptsJSON, &findings) != nil {
			continue
		}
		// A sibling that audited a different head commit does not cover a
		// re-review on a newer head SHA (WP-2362).
		if targetSHA != "" && sibToSHA != "" && !kernel.SameSHA(sibToSHA, targetSHA) {
			continue
		}
		// A finished sibling that found nothing to read does not suppress a
		// fallback audit.
		if status == AuditDone && findings == 0 {
			var sibAttempts []AuditAttempt
			if json.Unmarshal([]byte(sibAttemptsJSON), &sibAttempts) == nil && (&CodeAudit{Attempts: sibAttempts}).readNothing() {
				continue
			}
		}
		// The model it answered on may be the raised one, so the chain's own
		// slot is read too (WP-2405).
		if strings.EqualFold(model, wantModel) {
			return true
		}
		var chain []AgentModel
		if json.Unmarshal([]byte(modelsJSON), &chain) == nil && slot >= 0 && slot < len(chain) {
			if strings.EqualFold(auditModelName(chain[slot]), wantModel) {
				return true
			}
		}
	}
	return false
}

// auditSpentPoolUntil returns when owner's active auditSpent cooldown on pool
// ends, clearing and returning zero if a mid-window quota reset happened after
// the cooldown was recorded (WP-2998).
func (s *Service) auditSpentPoolUntil(ctx context.Context, owner int64, pool string, now time.Time) time.Time {
	for range 2 {
		until, at, ok := s.auditSpent.activeEntryPool(now, owner, pool)
		if !ok {
			return time.Time{}
		}
		if owner == 0 || !knownQuotaPool(pool) || !s.limitWasResetForPool(ctx, s.db.R, owner, pool, cliLimit{At: at.UnixMilli(), Until: until.UnixMilli()}, now) {
			return until
		}
		if s.auditSpent.clearPoolIfMatch(owner, pool, until, at) {
			return time.Time{}
		}
	}
	return s.auditSpent.poolUntil(now, owner, pool)
}

func (s *Service) auditSpentClaudeActive(ctx context.Context, owner int64, now time.Time) bool {
	return !s.auditSpentPoolUntil(ctx, owner, QuotaPoolClaude, now).IsZero()
}

// auditModelSpent reports whether m is known to be usage-limited right now for
// owner: either noted in auditSpent for m's exhaustion pool (claude, cursor,
// antigravity:3p, antigravity:gemini; per cli/model for multi-provider CLIs
// like opencode; WP-2570, WP-ADR178) or a quota window
// in m's pool reading >=99% whose reset hasn't passed (unless the owner
// explicitly turned Claude quota limits off via QuotaOffUntil; WP-2514, WP-2538).
func (s *Service) auditModelSpent(ctx context.Context, owner int64, m AgentModel, now time.Time) bool {
	if m.CLI == claudeCLI {
		if s.auditSpentClaudeActive(ctx, owner, now) {
			return true
		}
		if owner != 0 && s.claudeQuotaLimitsOffQ(ctx, s.db.R, owner, now) {
			return false
		}
	} else if s.auditSpentPoolUntil(ctx, owner, auditSpentPoolKey(m.CLI, m.Model), now).After(now) {
		return true
	}
	if pool := quotaPoolForCLI(m.CLI, m.Model); pool != "" && owner != 0 && s.quotaFullUntilPool(ctx, owner, pool, now).After(now) {
		return true
	}
	return false
}

// localAuditFallbackCandidates is the ordered list of local models Waypoint
// falls back to when gateway/audit cannot answer: Claude Code Sonnet while
// Claude Code quota is healthy, Antigravity Claude Sonnet 5.5 (antigravity:3p
// pool, preserving Claude-family cross-family review for Gemini-authored PRs)
// when Claude Code is exhausted, and Antigravity Gemini 4 Neon
// (antigravity:gemini pool) when Claude/3P is exhausted or excluded (WP-2514).
var localAuditFallbackCandidates = []AgentModel{claudeSonnetAuditModel, antigravitySonnetAuditModel, antigravityAuditModel}

// localAuditFallbackAllowed says whether a's chain, which ends at the
// gateway, may fall back to claude/sonnet on its owner's own runner when the
// gateway fails it (WP-2101): only the built-in chain (or a non-targeted
// paired :2 PR audit carved out of the built-in chain, Audit #2850.3), which
// no admin replaced and which doesn't name claude/sonnet already, never for a
// council-targeted family audit (Audit #2838.5), no sibling review-round audit
// already running claude/sonnet, only when Claude's family may audit the code
// (authorFamilyExclude: not a Claude session's, below the high-stakes bar, or
// a footprint check) unless waiver lets it past that (auditFamilyWaiver
// decides it, for every caller), not already covered by a paired first-head audit, and only with a
// runner online that would take the job. repo is a's, nil to read it.
func (s *Service) localAuditFallbackAllowed(ctx context.Context, a *CodeAudit, repo *stepRepo, waiver familyWaiver) bool {
	return s.localAuditFallbackModelAllowed(ctx, a, repo, waiver, claudeSonnetAuditModel)
}

// localAuditCandidates is localAuditFallbackCandidates with the newest
// Antigravity Sonnet ownerID's runners offer.
func (s *Service) localAuditCandidates(ctx context.Context, ownerID int64) []AgentModel {
	return []AgentModel{claudeSonnetAuditModel, s.antigravitySonnetAuditModelFor(ctx, ownerID), antigravityAuditModel}
}

func (s *Service) pickLocalAuditFallback(ctx context.Context, a *CodeAudit, repo *stepRepo, waiver familyWaiver) (AgentModel, bool) {
	now := s.now()
	var priorFamilies []string
	if a != nil && auditAllowsRouting(a.Purpose, a.requestKey, a.targetFamily) {
		priorFamilies = s.loadAuditPriorState(ctx, s.auditRoutingContextFor(ctx, a), now.UnixMilli()).priorFamilies
	}
	return s.pickLocalAuditFallbackRanked(ctx, a, repo, waiver, priorFamilies, false, nil, now)
}

// pickLocalAuditFallbackRanked chooses the best eligible local fallback model,
// preferring fresh model families (not in priorFamilies) and pools with more
// quota headroom (not ahead of pace before ahead of pace), breaking ties by
// localAuditCandidates order (WP-2839).
func (s *Service) pickLocalAuditFallbackRanked(
	ctx context.Context,
	a *CodeAudit,
	repo *stepRepo,
	waiver familyWaiver,
	priorFamilies []string,
	cursorYielding bool,
	accept func(AgentModel) bool,
	now time.Time,
) (AgentModel, bool) {
	var best AgentModel
	bestSet := false
	bestTier := 99
	bestHeadroom := 0.0
	for _, cand := range s.localAuditCandidates(ctx, a.ownerID) {
		if accept != nil && !accept(cand) {
			continue
		}
		if !s.localAuditFallbackModelAllowedOpt(ctx, a, repo, waiver, cand, cursorYielding) {
			continue
		}
		fresh := len(priorFamilies) == 0 || !slices.Contains(priorFamilies, modelFamilyOf(auditModelName(cand)))
		lp := s.localPoolPaceFor(ctx, a.ownerID, cand, now)
		tier := 0
		if !fresh {
			tier += 2
		}
		if lp.ahead {
			tier++
		}
		if !bestSet || tier < bestTier || (tier == bestTier && lp.headroom > bestHeadroom) {
			best = cand
			bestSet = true
			bestTier = tier
			bestHeadroom = lp.headroom
		}
	}
	return best, bestSet
}

// reviewAuditLocalFallbackBlocked reports whether a pre-PR review audit must
// not silently append any local fallback (Claude or Antigravity) because
// Claude quota is nearing exhaustion with low-quota review skip allowed or
// the Claude gate is paused (WP-2393, WP-2514): planReview must route or
// defer instead.
func (s *Service) reviewAuditLocalFallbackBlocked(ctx context.Context, a *CodeAudit) bool {
	if a == nil || a.Purpose != AuditReview || a.ownerID == 0 {
		return false
	}
	pid := s.resolveQuotaProjectID(ctx, a.projectID, 0, a.Repo)
	if pid != 0 {
		if dec, _, err := s.roundQuotaDecision(ctx, a.ownerID, pid); err == nil && dec.Low {
			if allowed, aerr := s.repoAllowsLowQuotaReviewSkip(ctx, pid, a.Repo); aerr == nil && allowed {
				return true
			}
		}
	}
	return s.claudeGateFor(ctx, s.reviewStepForAudit(ctx, a, pid)).paused()
}

// reviewStepForAudit resolves the real review step/session context for a
// pre-PR review audit (from request_key "review-round:<id>...") so
// claudeGateFor respects manual-session ownership instead of defaulting to a
// synthetic session-less stepRow (WP-2850).
func (s *Service) reviewStepForAudit(ctx context.Context, a *CodeAudit, pid int64) *stepRow {
	st := &stepRow{userID: a.ownerID, projectID: pid}
	rest, ok := strings.CutPrefix(a.requestKey, "review-round:")
	if !ok {
		return st
	}
	idStr, _, _ := strings.Cut(rest, ":")
	roundID, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || roundID <= 0 {
		return st
	}
	if loaded, serr := scanStep(s.db.R.QueryRowContext(ctx, `SELECT `+stepCols+` FROM autopilot_steps WHERE review_id = ? ORDER BY id DESC LIMIT 1`, roundID)); serr == nil {
		if loaded.projectID == 0 {
			loaded.projectID = pid
		}
		return loaded
	}
	var sessionID sql.NullInt64
	var createdAt int64
	if err := s.db.R.QueryRowContext(ctx, `SELECT session_id, created_at FROM work_log WHERE id = ? AND kind = 'review'`, roundID).Scan(&sessionID, &createdAt); err == nil && sessionID.Valid {
		st.sessionID = sessionID.Int64
		st.createdAt = createdAt
	}
	return st
}

// auditQuotaPool returns the tracked quota pool subject to poolQuotaHoldFor
// gating for audit model m (Claude Code or Antigravity Gemini/3P; empty for
// unpaced CLIs; WP-2617).
func auditQuotaPool(m AgentModel) string {
	if !strings.EqualFold(m.CLI, claudeCLI) && !strings.EqualFold(m.CLI, assessorCLI) {
		return ""
	}
	return quotaPoolForCLI(strings.ToLower(m.CLI), m.Model)
}

// localAuditCandidateReady reports whether cand is eligible to run on an online
// runner of a.ownerID right now: not already in a.chain, meets the bar floor
// (for Antigravity), not spent, not held by its quota pool (for Claude and
// Antigravity), and backed by an online audit runner that can take the job.
// Shared by localAuditFallbackModelAllowed and tryPanelSynthesizerFallback
// (WP-2514, WP-2617).
func (s *Service) localAuditCandidateReady(ctx context.Context, a *CodeAudit, repo **stepRepo, cand AgentModel, now time.Time) bool {
	if slices.Contains(a.chain, cand) {
		return false
	}
	if cand.CLI == assessorCLI && !nonGatewayModelMeetsBar(cand, a.Weakest) {
		return false
	}
	if s.auditModelSpent(ctx, a.ownerID, cand, now) {
		return false
	}
	if pool := auditQuotaPool(cand); pool != "" {
		// Deliberate fail-open on transient DB read faults (matching claudeGateFor).
		if hold, qerr := s.poolQuotaHoldFor(ctx, s.db.R, a.ownerID, a.projectID, pool); qerr != nil {
			if readFault(qerr) {
				s.log.WarnContext(ctx, "read quota pool for local audit fallback", "audit", a.ID, "owner", a.ownerID, "pool", pool, "err", qerr)
			}
		} else if hold != nil {
			s.log.InfoContext(ctx, "skipping local audit fallback: quota held", "audit", a.ID, "owner", a.ownerID, "pool", pool, "kind", hold.Kind)
			return false
		}
	}
	if *repo == nil {
		f, err := s.forgeByID(ctx, a.forgeID)
		if err != nil {
			s.log.WarnContext(ctx, "read an audit's forge for its local fallback", "audit", a.ID, "repo", a.Repo, "err", err)
			return false
		}
		*repo = &stepRepo{Forge: f, Repo: a.Repo}
	}
	if !s.hasOnlineAuditCLI(ctx, a.ownerID, cand.CLI) {
		return false
	}
	raw, _ := json.Marshal(auditJob(a, *repo, cand))
	return s.hasOnlineRunner(ctx, a.ownerID, JobAudit, raw)
}

// gatewayAttemptFallbackEligible reports whether a gateway attempt in the
// current retry round failed in a way that permits local fallback (matching
// settleAuditMode's gatewayFault and advanceAuditNow's gatewaySkip /
// EnqueueRunnerJob failure paths).
func gatewayAttemptFallbackEligible(a *CodeAudit, x AuditAttempt) bool {
	if a == nil || x.Round != a.Retries || !isGatewayAttempt(x) || x.Outcome == "answered" {
		return false
	}
	isRound := roundOfKey(a.requestKey) != 0
	noBar := !isRound && sonnetMeetsBar(a.Weakest)
	if x.GatewayError != "" {
		return x.GatewayError != gatewayNoModelAtBar || noBar
	}
	if x.Job == 0 {
		if x.Outcome != "unavailable" && x.Outcome != "busy" && x.Outcome != "spent" {
			return false
		}
		if strings.Contains(x.Error, gatewayNoModelAtBar) {
			return noBar
		}
		return true
	}
	return x.Outcome == "unavailable"
}

// yieldBypassesGateway reports whether yielding a's current Cursor slot to a
// local model would pass over a gateway slot still owed its turn: no gateway
// attempt of this round has failed in a way that permits local fallback, and a
// gateway slot either comes before this one, can run now, or can't for a
// reason that permits none. A later gateway slot that can't run (runner
// offline, or gatewaySkip refuses it) gives the yield nowhere else to go.
func (s *Service) yieldBypassesGateway(ctx context.Context, a *CodeAudit, repo *stepRepo, now time.Time) bool {
	if slices.ContainsFunc(a.Attempts, func(x AuditAttempt) bool { return gatewayAttemptFallbackEligible(a, x) }) {
		return false
	}
	for i, x := range a.chain {
		if x.CLI != GatewayCLI {
			continue
		}
		if i < a.Slot || s.slotModelRunnable(ctx, a, repo, x, now) {
			return true
		}
		outcome, why := s.gatewaySkip(ctx, a, x)
		if !gatewayAttemptFallbackEligible(a, AuditAttempt{Model: auditModelName(x), Round: a.Retries, Outcome: cmp(outcome, "unavailable"), Error: why}) {
			return true
		}
	}
	return false
}

// demotedCursorAfterFailedGW reports whether a's chain ends in one or more
// demoted direct-Cursor slots after a gateway entry (as routeAuditChain
// produces when Cursor is exhausted, ahead of pace, or cold-rotated behind
// gateway/audit), AND in this retry round the gateway failed with a
// fallback-eligible fault AND every trailing Cursor slot after it has already
// been skipped or failed (WP-2573).
func demotedCursorAfterFailedGW(a *CodeAudit) bool {
	if a == nil || len(a.chain) < 2 {
		return false
	}
	gwIdx := -1
	for i := len(a.chain) - 1; i >= 0; i-- {
		if a.chain[i].CLI == GatewayCLI {
			gwIdx = i
			break
		}
	}
	if gwIdx < 0 || gwIdx >= len(a.chain)-1 {
		return false
	}
	hasCursor := false
	for _, trailing := range a.chain[gwIdx+1:] {
		if strings.EqualFold(trailing.CLI, "cursor") {
			hasCursor = true
			continue
		}
		if !isCursorYieldSubstitute(a, auditModelName(trailing)) {
			return false
		}
	}
	if !hasCursor {
		return false
	}
	if !slices.ContainsFunc(a.Attempts, func(x AuditAttempt) bool {
		return gatewayAttemptFallbackEligible(a, x)
	}) {
		return false
	}
	for _, trailing := range a.chain[gwIdx+1:] {
		want := auditModelName(trailing)
		tried := slices.ContainsFunc(a.Attempts, func(x AuditAttempt) bool {
			if x.Round != a.Retries || !strings.EqualFold(x.Model, want) || x.Outcome == "" || x.Outcome == "answered" {
				return false
			}
			// A Cursor yield attempt defers Cursor ahead of a substitute rather
			// than exhausting Cursor itself.
			if strings.EqualFold(trailing.CLI, "cursor") && x.Outcome == "skipped" && strings.HasPrefix(x.Error, cursorYieldAttemptPrefix) {
				return false
			}
			return true
		})
		if !tried {
			return false
		}
	}
	return true
}

func (s *Service) localAuditFallbackModelAllowed(ctx context.Context, a *CodeAudit, repo *stepRepo, waiver familyWaiver, cand AgentModel) bool {
	return s.localAuditFallbackModelAllowedOpt(ctx, a, repo, waiver, cand, false)
}

func (s *Service) localAuditFallbackModelAllowedOpt(ctx context.Context, a *CodeAudit, repo *stepRepo, waiver familyWaiver, cand AgentModel, cursorYielding bool) bool {
	n := len(a.chain)
	if n == 0 || n >= auditMaxModels || slices.Contains(a.chain, cand) {
		return false
	}
	// Allow fallback from a chain ending at gateway/audit, from a routed chain
	// where gateway/audit failed and every trailing demoted Cursor slot was
	// skipped or failed (WP-2573), from a Cursor slot yielding to a healthier
	// or fresher local fallback (WP-2839), from an already appended local
	// fallback after gateway/audit or a yielded Cursor slot, or from a chain
	// ending at a spent Claude slot (including AuditCheck, Claude-only chains,
	// and AllowClaudeSonnet without gateway, or an Antigravity fallback
	// appended after a spent Claude slot; WP-2514).
	var endsAtSpentClaude bool
	if cursorYielding {
		if a.Slot >= n || !strings.EqualFold(a.chain[a.Slot].CLI, "cursor") {
			return false
		}
		if s.yieldBypassesGateway(ctx, a, repo, s.now()) {
			return false
		}
	} else {
		endsAtGW := a.chain[n-1].CLI == GatewayCLI
		endsAtDemotedCursorAfterGW := demotedCursorAfterFailedGW(a)
		endsAtLocalAfterGW := slices.ContainsFunc(a.chain[:n-1], func(x AgentModel) bool { return x.CLI == GatewayCLI }) &&
			(slices.Contains(localAuditFallbackCandidates, a.chain[n-1]) || isAntigravitySonnetModel(a.chain[n-1]))
		appended := slices.ContainsFunc(a.Attempts, func(x AuditAttempt) bool { return x.FellBackTo == auditModelName(a.chain[n-1]) })
		endsAtSpentClaude = cand.CLI == assessorCLI && len(a.Attempts) > 0 &&
			((a.chain[n-1].CLI == claudeCLI && a.Attempts[len(a.Attempts)-1].Outcome == "spent") ||
				(appended && (isAntigravitySonnetModel(a.chain[n-1]) || a.chain[n-1] == antigravityAuditModel) && slices.ContainsFunc(a.chain[:n-1], func(x AgentModel) bool { return x.CLI == claudeCLI })))
		if !endsAtGW && !endsAtDemotedCursorAfterGW && !endsAtLocalAfterGW && !endsAtSpentClaude {
			return false
		}
	}
	if s.reviewAuditLocalFallbackBlocked(ctx, a) {
		return false
	}
	if a.targetFamily != "" {
		return false
	}
	fallbackName := auditModelName(cand)
	if s.roundHasSiblingModelAudit(ctx, a, fallbackName) {
		s.log.InfoContext(ctx, "skipping duplicate local audit fallback: sibling review-round audit already runs model", "audit", a.ID, "model", fallbackName)
		return false
	}
	if waiver == "" && gatewayExcludes(authorFamilyExclude(a), fallbackName) {
		return false
	}
	if a.Purpose == "" {
		peer := s.prAuditPeerState(ctx, a)
		if peer.fam == modelFamilyOf(fallbackName) ||
			(peer.deferWait && !gatewayExcludes(peer.peerJobExclude, fallbackName)) {
			return false
		}
	}
	st, err := readAuditModelSettings(ctx, s.db.R)
	if err != nil {
		s.log.WarnContext(ctx, "read audit model settings for a local fallback", "audit", a.ID, "err", err)
		return false
	}
	pairedSecondGW := a.Purpose == "" && isPRAuditSecondKey(a.requestKey)
	asked := askedModels(a)
	if !endsAtSpentClaude && (len(st.Models) > 0 || (a.explicitModels && !pairedSecondGW) || (!s.isDefaultAuditModels(ctx, asked) && !pairedSecondGW && !isDefaultFootprintModels(a.Purpose, asked))) {
		return false
	}
	return s.localAuditCandidateReady(ctx, a, &repo, cand, s.now())
}

// tryLocalAuditFallback appends the first eligible local fallback model
// (claude/sonnet, or antigravity/gemini-4-neon-high when Claude is exhausted
// or excluded) to a's chain and queues it, so Waypoint still audits the change
// rather than stalling on a busy gateway or spent Claude quota.
func (s *Service) tryLocalAuditFallback(ctx context.Context, a *CodeAudit, repo *stepRepo, waiver familyWaiver) bool {
	if len(a.Attempts) == 0 {
		return false
	}
	cand, ok := s.pickLocalAuditFallback(ctx, a, repo, waiver)
	if !ok {
		return false
	}
	s.appendLocalAuditFallback(ctx, a, cand, waiver)
	return true
}

// promoteChainSlot moves a.chain[targetSlot] (targetSlot > a.Slot) ahead of
// a.Slot, shifting a.chain[a.Slot:targetSlot] right by one so execution stays
// strictly linear and forward-only (WP-2839).
func (s *Service) promoteChainSlot(ctx context.Context, a *CodeAudit, targetSlot int) {
	chosen := a.chain[targetSlot]
	copy(a.chain[a.Slot+1:targetSlot+1], a.chain[a.Slot:targetSlot])
	a.chain[a.Slot] = chosen
	a.Models = auditModelNames(a.chain)
	s.requeueAudit(ctx, a, a.Slot, a.Retries, nil)
}

// insertLocalAuditFallback inserts cand ahead of a.chain[a.Slot] (shifting the
// yielded Cursor slot right by one) so substitutes run before Cursor and Cursor
// stays the trailing fallback in a strictly forward-only chain (WP-2839).
func (s *Service) insertLocalAuditFallback(ctx context.Context, a *CodeAudit, cand AgentModel, waiver familyWaiver) {
	s.recordLocalAuditFallbackNote(ctx, a, cand, waiver)
	a.chain = slices.Insert(a.chain, a.Slot, cand)
	a.Models = auditModelNames(a.chain)
	s.requeueAudit(ctx, a, a.Slot, a.Retries, nil)
}

func (s *Service) appendLocalAuditFallback(ctx context.Context, a *CodeAudit, cand AgentModel, waiver familyWaiver) {
	s.recordLocalAuditFallbackNote(ctx, a, cand, waiver)
	slot := len(a.chain)
	a.chain = append(a.chain, cand)
	a.Models = auditModelNames(a.chain)
	s.requeueAudit(ctx, a, slot, a.Retries, nil)
}

// recordLocalAuditFallbackNote annotates a's last attempt with FellBackTo and
// any family-waiver reason before adding cand to a.chain.
func (s *Service) recordLocalAuditFallbackNote(ctx context.Context, a *CodeAudit, cand AgentModel, waiver familyWaiver) {
	name := auditModelName(cand)
	why := string(waiver)
	if why == "" && footprintFamilyExempt(a) {
		why = "footprint check"
	} else if why == "" && a.Purpose == AuditCheck {
		why = "mark check"
	}
	waivedFamily := why != "" && gatewayExcludes(auditFamilyExclude(a.Weakest, a.authorModel), name)
	last := &a.Attempts[len(a.Attempts)-1]
	last.FellBackTo = name
	if waivedFamily {
		note := "same-family exclusion waived on " + why
		if last.Error != "" {
			last.Error += " (" + note + ")"
		} else {
			last.Error = note
		}
	}
	s.log.InfoContext(ctx, "gateway audit failed; falling back to a local model", "audit", a.ID, "fallback", name, "family_waiver", waivedFamily, "waiver_reason", why, "purpose", a.Purpose)
}

// isCursorYieldSubstitute says whether Waypoint put model name ahead of a
// yielded Cursor slot (insertLocalAuditFallback).
func isCursorYieldSubstitute(a *CodeAudit, name string) bool {
	return slices.ContainsFunc(a.Attempts, func(x AuditAttempt) bool {
		return x.FellBackTo == name && strings.HasPrefix(x.Error, cursorYieldAttemptPrefix)
	})
}

// supersededSubstitute says which of a's attempts, by index, are of a
// substitute Waypoint added for a yielded Cursor slot whose own job then ran
// in this pass. Such a substitute's usage limit or unreadable answer doesn't
// say how the audit ends (WP-2839). A slot the yield only moved ahead
// (promoteChainSlot) is not one: the chain asked for that model, so it counts
// as it would have after Cursor.
func supersededSubstitute(a *CodeAudit) func(i int) bool {
	cursorJob := -1
	for i, x := range a.Attempts {
		if x.Round == a.Retries && x.Job != 0 && isCursorModel(x.Model) && !refusedEscalation(x) {
			cursorJob = i
		}
	}
	return func(i int) bool {
		return i < cursorJob && a.Attempts[i].Round == a.Retries && isCursorYieldSubstitute(a, a.Attempts[i].Model)
	}
}

// stripCursorYieldFallbacks removes local substitutes inserted ahead of a
// yielded Cursor slot before starting a fresh full-chain retry pass, so a new
// round re-evaluates gateway/audit and current pool pace cleanly (WP-2839).
func stripCursorYieldFallbacks(a *CodeAudit) {
	if a == nil || len(a.chain) == 0 {
		return
	}
	kept := make([]AgentModel, 0, len(a.chain))
	for _, m := range a.chain {
		if !isCursorYieldSubstitute(a, auditModelName(m)) {
			kept = append(kept, m)
		}
	}
	if len(kept) > 0 && len(kept) != len(a.chain) {
		a.chain = kept
		a.Models = auditModelNames(a.chain)
	}
}

// fellBack says whether any entry of a's chain is a local fallback Waypoint
// added (tryLocalAuditFallback), not one that was asked for.
func fellBack(a *CodeAudit) bool {
	return slices.ContainsFunc(a.Attempts, func(x AuditAttempt) bool { return x.FellBackTo != "" })
}

// askedModels is a's chain as it was asked for: without any local fallback(s)
// Waypoint added (either appended at the tail or inserted ahead of a yielded
// Cursor slot).
func askedModels(a *CodeAudit) []string {
	counts := make(map[string]int)
	for _, x := range a.Attempts {
		if x.FellBackTo != "" {
			counts[x.FellBackTo]++
		}
	}
	if len(counts) == 0 {
		return a.Models
	}
	keep := make([]bool, len(a.Models))
	for i := len(a.Models) - 1; i >= 0; i-- {
		if counts[a.Models[i]] > 0 {
			counts[a.Models[i]]--
			continue
		}
		keep[i] = true
	}
	out := make([]string, 0, len(a.Models))
	for i, m := range a.Models {
		if keep[i] {
			out = append(out, m)
		}
	}
	return out
}

// totalUnreadableTries counts the audit's answers out of form for model name
// across every pass of the chain (WP-2617).
func totalUnreadableTries(a *CodeAudit, name string) int {
	n := 0
	for _, x := range a.Attempts {
		if !refusedEscalation(x) && x.Outcome == "unreadable" && x.Model == name {
			n++
		}
	}
	return n
}

// unreadableTries counts the audit's answers out of form at its current model:
// across all passes for local CLIs (so busy-gateway retries cannot multiply a
// broken local CLI into 2×4 attempts; WP-2617), and in the current pass for
// gateway/audit where OpenLLMs rotates upstream models between passes.
func unreadableTries(a *CodeAudit) int {
	m := a.chain[a.Slot]
	name := auditModelName(m)
	if m.CLI != GatewayCLI {
		return totalUnreadableTries(a, name)
	}
	n := 0
	for _, x := range a.Attempts {
		if x.Round == a.Retries && x.Outcome == "unreadable" && x.Model == name {
			n++
		}
	}
	return n
}

// endAuditChain decides what follows the chain's last model failing, last
// being why it did: the whole chain again later when a model was busy, or
// the audit's end.
func (s *Service) endAuditChain(ctx context.Context, a *CodeAudit, last string) {
	if s.tryPanelSynthesizerFallback(ctx, a, nil) {
		return
	}
	superseded := supersededSubstitute(a)
	var busy, spent, unreadable bool
	for i, x := range a.Attempts {
		if x.Round != a.Retries || refusedEscalation(x) {
			continue
		}
		busy = busy || x.Outcome == "busy" || x.GatewayError == GatewayStalled
		if superseded(i) {
			continue
		}
		spent = spent || x.Outcome == "spent"
		unreadable = unreadable || x.Outcome == "unreadable"
	}
	switch {
	case busy && a.Retries < auditMaxRetries:
		stripCursorYieldFallbacks(a)
		at := s.now().Add(auditRetryStep * time.Duration(a.Retries+1))
		s.requeueAudit(ctx, a, 0, a.Retries+1, &at)
	case spent:
		s.endAudit(ctx, a, AuditLimited, "Every model hit a usage limit ("+last+"). "+auditLimitAdvice(a.chain), nil)
	case busy:
		s.failAudit(ctx, a, fmt.Sprintf("Every model was still busy after %d tries: %s", auditMaxRetries+1, last))
	case unreadable:
		s.endAuditFailed(ctx, a, "No model answered in the findings form; the last answer is kept as it came.")
	default:
		s.endAuditFailed(ctx, a, last)
	}
}

// endAuditFailed ends a chain that failed on an error. A pull request's own
// audit that failed on a passing fault runs its whole chain once more after
// auditRetryStep, as its merge would otherwise go ahead with the head
// unaudited (WP-1916); auditGoingErr holds the merge meanwhile. It does so
// once, however many passes busy models took before, and only while the pull
// request is open on the change the audit read. A pass that timed out, whose
// runner went silent, or whose job no runner took in a day, is not run again:
// the pull request waits on an audit that is going, and a second long wait
// would hold it twice as long.
// A pass that hit a usage limit is not run again either.
func (s *Service) endAuditFailed(ctx context.Context, a *CodeAudit, why string) {
	if s.tryPanelSynthesizerFallback(ctx, a, nil) {
		return
	}
	own, err := s.isPRAudit(ctx, a)
	var rerun bool
	if err == nil && own {
		rerun, err = s.owesRerun(ctx, a)
	}
	if err != nil {
		// Not ended on a guess: CheckAudits comes to it again.
		s.log.WarnContext(ctx, "read whether a failed audit runs again", "audit", a.ID, "err", err)
		return
	}
	if rerun {
		stripCursorYieldFallbacks(a)
		a.Attempts[len(a.Attempts)-1].Rerun = true
		at := s.now().Add(auditRetryStep)
		s.requeueAudit(ctx, a, 0, a.Retries+1, &at)
		return
	}
	if own && a.Retries > 0 {
		why += fmt.Sprintf(" (tried %d times, the whole chain each time)", a.Retries+1)
	}
	s.failAudit(ctx, a, why)
}

// owesRerun says whether a pull request's own audit, its chain just failed,
// runs once more (endAuditFailed).
func (s *Service) owesRerun(ctx context.Context, a *CodeAudit) (bool, error) {
	if len(a.Attempts) == 0 || a.PRID == nil {
		return false, nil
	}
	superseded := supersededSubstitute(a)
	for i, x := range a.Attempts {
		if refusedEscalation(x) {
			continue
		}
		// A superseded substitute's usage limit doesn't cost Cursor its rerun;
		// the time it took still counts.
		spent := x.Outcome == "spent" && !superseded(i)
		slow := spent || x.Outcome == "timeout" || x.Error == runnerSilentError || x.Error == runnerUntakenError || x.Error == auditHeldError
		if x.Rerun || x.Round == a.Retries && slow {
			return false, nil
		}
	}
	pr, err := s.prByID(ctx, s.db.R, *a.PRID)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil || (pr.State != "open" && pr.State != "draft") {
		return false, err
	}
	heads, err := s.sameChangeHeads(ctx, pr)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(heads, func(h string) bool { return sameSHA(a.Ref, h) }), nil
}

// isPRAudit: the audit is a pull request's own (WP-1852), as against one a
// person, an automation or a review round asked for.
func (s *Service) isPRAudit(ctx context.Context, a *CodeAudit) (bool, error) {
	var own bool
	err := s.db.R.QueryRowContext(ctx, `SELECT purpose = '' AND request_key LIKE 'pr-audit:%' FROM code_audits WHERE id = ?`, a.ID).Scan(&own)
	return own, err
}

// auditLimitAdvice says when a chain whose every model hit a usage limit
// is worth running again: Cursor's allowance comes back with the plan's
// cycle, which is said only of a chain that went through Cursor.
func auditLimitAdvice(chain []AgentModel) string {
	if slices.ContainsFunc(chain, func(m AgentModel) bool { return m.CLI == "cursor" }) {
		return "Cursor's included usage comes back with the plan's next cycle: run it again then, or with another model."
	}
	return "Run it again when the limits reset, or with another model."
}

// requeueAudit sends an audit back to the queue for the next model (or,
// with at, the whole chain again later). The audit is running, or queued
// still when the chain's last entries were passed over (advanceAudit).
func (s *Service) requeueAudit(ctx context.Context, a *CodeAudit, slot, retries int, at *time.Time) {
	err := s.write(ctx, SystemActor(), func(t *tx) error { return s.requeueAuditTx(ctx, t, a, slot, retries, at) })
	if err != nil {
		s.log.WarnContext(ctx, "queue an audit's next model", "audit", a.ID, "err", err)
		return
	}
	if len(a.HelperRuns) > 0 {
		s.kickRunners()
	}
}

// requeueAuditTx is requeueAudit's write, for a caller that has more to do
// in the same transaction (passQueuedAudit).
func (s *Service) requeueAuditTx(ctx context.Context, t *tx, a *CodeAudit, slot, retries int, at *time.Time) error {
	var retryAt any
	if at != nil {
		retryAt = at.UnixMilli()
	}
	mb, _ := json.Marshal(a.chain)
	res, err := t.ExecContext(ctx, `UPDATE code_audits SET status = ?, job_id = NULL, slot = ?, retries = ?, retry_at = ?, attempts = ?, answer = ?, models = ? WHERE id = ? AND status IN (?, ?)`,
		AuditQueued, slot, retries, retryAt, attemptsJSON(a.Attempts), a.Answer, string(mb), a.ID, AuditRunning, AuditQueued)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n > 0 && len(a.HelperRuns) > 0 {
		if err := s.insertHelperRuns(ctx, t, a.ID, a.HelperRuns, false, s.nowMS()); err != nil {
			return err
		}
		t.emit(&Event{Kind: EvReviewLoopRecorded, ProjectID: a.projectID})
	}
	t.emit(&Event{Kind: EvCodeAudit, ProjectID: a.projectID, Old: AuditRunning, New: AuditQueued, Data: map[string]any{"audit": a.ID}})
	return nil
}

// runnerStoppedError is the error of a job whose runner was stopped under it
// (cmd/wp/runner.go), as against one a person cancelled.
const runnerStoppedError = "The runner was stopped."

// runnerSilentError is the error of an attempt whose runner took the job and
// never reported back.
const runnerSilentError = "the runner that took it went silent and never reported back"

// runnerUntakenError is the error of an attempt whose job expired with no
// runner having taken it.
const runnerUntakenError = "no runner took it within a day"

// auditHeldError is the error of an attempt whose job expired while Claude
// quota held it back from every runner, or couldn't be read (expiredInHold).
const auditHeldError = "it expired while Claude quota held it back or couldn't be read"

// jobWhy is a failed job's reason in a line.
func jobWhy(j *stepJob) string {
	if strings.TrimSpace(j.Error) != "" {
		return j.Error
	}
	lines := strings.Split(strings.TrimSpace(lastBytes(j.Tail, 1500)), "\n")
	return cmp(strings.TrimSpace(lines[len(lines)-1]), "the job failed")
}

// spentWords say a plan's usage for the cycle is used up; busyWords that
// the model or provider is busy for now.
var (
	spentWords = []string{"quota", "usage limit", "spend limit", "out of usage", "hit your limit", "credit balance", "resource_exhausted", "included usage",
		"upgrade your plan", "billing"}
	busyWords = []string{"rate limit", "rate-limit", "429", "too many requests", "overloaded", "capacity", "529", "temporarily unavailable",
		"try again later", "high demand", "server busy", "503"}
)

// emptyOutputFailure reports whether a failed runner job ended cleanly with
// empty JSONSchema output (tagged empty_output=true by runAgentCLI; WP-2840,
// 6536.1) so code audits keep unreadable-retry and cross-pass cap semantics
// (WP-2617) instead of treating it as a generic model error.
func emptyOutputFailure(j *stepJob) bool {
	if j == nil {
		return false
	}
	b, ok := j.Result["empty_output"].(bool)
	return ok && b
}

// auditFailureKind sorts a failed job: spent (a plan's usage), busy (try
// again later), timeout, unreadable (clean empty JSONSchema output), and model
// (another model may do), or error (the work itself failed, which another model
// won't change).
func auditFailureKind(j *stepJob) string {
	text := strings.ToLower(j.Error + "\n" + lastBytes(j.Tail, 1500))
	has := func(words []string) bool {
		return slices.ContainsFunc(words, func(w string) bool { return strings.Contains(text, w) })
	}
	switch {
	case has(spentWords) || usagePhrase.MatchString(text):
		return "spent"
	case has(busyWords):
		return "busy"
	case strings.Contains(text, "timed out"):
		return "timeout"
	case emptyOutputFailure(j):
		return "unreadable"
	case modelFailure(j):
		return "model"
	}
	return "error"
}

// auditAnswer is a model's answer, cleaned.
type auditAnswer struct {
	Summary            string
	Findings           []CodeAuditFinding
	raised             int
	floorCut, guardCut int
	cutJSON            string
	cutShort           bool
}

// flexInt is a number a model may write as a string ("123", "L123").
type flexInt int

func (n *flexInt) UnmarshalJSON(b []byte) error {
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return nil
	}
	switch x := v.(type) {
	case float64:
		*n = flexInt(x)
	case string:
		x = strings.TrimLeft(strings.TrimSpace(x), "Ll#")
		if i := strings.IndexFunc(x, func(r rune) bool { return r < '0' || r > '9' }); i >= 0 {
			x = x[:i]
		}
		k, _ := strconv.Atoi(x)
		*n = flexInt(k)
	}
	return nil
}

// severityAliases are the labels reviewers write for auditSeverities'
// four. One no entry reads is held as medium (parseAuditAnswer), so the
// words for "barely matters" are here: read as medium, a "trivial" finding
// the session fixed was a signal for another round on three stakes tiers
// of four (WP-1320's audit).
var severityAliases = map[string]string{"p0": "critical", "blocker": "critical", "severe": "critical", "p1": "high", "major": "high", "serious": "high",
	"important": "high", "p2": "medium", "moderate": "medium", "med": "medium", "p3": "low", "p4": "low", "minor": "low", "info": "low",
	"informational": "low", "nit": "low", "nitpick": "low", "trivial": "low", "cosmetic": "low", "style": "low", "suggestion": "low", "note": "low"}

// errNoFindingsList: an answer that parses as JSON but holds no findings
// list. The schema asked requires one (auditSchema: an empty list says
// nothing was found), so an answer without it ("{}", a refusal wrapped in
// an object, a reply cut short) says nothing about the change; read as
// "found nothing" it ended a review round clean on no review at all
// (WP-1320's audit). The attempt is unreadable instead, and the next model
// is asked.
var errNoFindingsList = errors.New("its answer has no findings list")

// AuditSeverity is a severity as the server keeps it: lower-case, a reviewer's
// label read as one of auditSeverities, anything it doesn't know "medium". The
// runner's check of findings uses it too, so it checks the findings the
// server keeps.
func AuditSeverity(raw string) string {
	sev := strings.ToLower(strings.TrimSpace(raw))
	if v, ok := severityAliases[strings.Fields(sev + " x")[0]]; ok {
		sev = v
	}
	if !slices.Contains(auditSeverities, sev) {
		sev = "medium"
	}
	return sev
}

// AuditSeverityRank orders severities worst first (0 is critical). parseAuditAnswer
// sorts by it, and keep then cuts from the end.
func AuditSeverityRank(sev string) int {
	return slices.Index(auditSeverities, sev)
}

// parseAuditAnswer reads a job's answer into findings.
func parseAuditAnswer(result map[string]any) (*auditAnswer, error) {
	var out struct {
		Summary  string `json:"summary"`
		Findings *[]struct {
			Title    string  `json:"title"`
			Path     string  `json:"path"`
			Line     flexInt `json:"line"`
			Severity string  `json:"severity"`
			Problem  string  `json:"problem"`
			Confirm  string  `json:"confirm"`
			RefersTo string  `json:"refers_to"`
			// What the runner's helpers add (WP-1320): the check's verdict
			// and evidence, and the panel leads the runner names.
			Verdict  string `json:"verdict"`
			Evidence string `json:"verdict_note"`
			Lead     string `json:"lead"`
			// Leads is the panel problems a finding the runner added
			// stands for (goals.1): data, not text in its problem.
			Leads []string `json:"leads"`
		} `json:"findings"`
	}
	err := decodeRunnerAnswerFit(result, &out, func() bool { return out.Findings != nil })
	if err == nil && out.Findings == nil {
		err = errNoFindingsList
	}
	if err != nil {
		text := strings.TrimSpace(anyString(result["answer"]))
		if strings.Trim(strings.ToUpper(text), " \n.!*_`") == "NO FINDINGS" {
			return &auditAnswer{Summary: "No findings."}, nil
		}
		return nil, err
	}
	a := &auditAnswer{Summary: strings.TrimSpace(out.Summary), raised: len(*out.Findings)}
	for _, f := range *out.Findings {
		title, problem := strings.TrimSpace(f.Title), strings.TrimSpace(f.Problem)
		if title == "" && problem == "" {
			continue
		}
		if title == "" {
			title = excerpt(strings.SplitN(problem, "\n", 2)[0], 120)
		}
		sev := AuditSeverity(f.Severity)
		p, line := cleanAuditPath(f.Path, int(f.Line))
		a.Findings = append(a.Findings, CodeAuditFinding{Title: excerpt(title, 200), Path: p, Line: line, Severity: sev,
			Problem: excerpt(problem, 4000), Confirm: excerpt(strings.TrimSpace(f.Confirm), 2000), Verdict: cleanVerdict(f.Verdict), RefersTo: cleanLedgerRef(f.RefersTo),
			VerdictNote: excerpt(strings.TrimSpace(f.Evidence), 2000), Lead: strings.Join(leadIDs(strings.Join(append([]string{f.Lead}, f.Leads...), ",")), ",")})
	}
	slices.SortStableFunc(a.Findings, func(x, y CodeAuditFinding) int {
		return AuditSeverityRank(x.Severity) - AuditSeverityRank(y.Severity)
	})
	if a.Summary == "" {
		a.Summary = fmt.Sprintf("%d finding%s.", len(a.Findings), plural(len(a.Findings)))
	}
	return a, nil
}

// cleanAuditPath makes a finding's file relative to the repository; a file
// outside it (an absolute path, one that climbs out) is dropped.
func cleanAuditPath(p string, line int) (string, int) {
	p = strings.Trim(strings.TrimSpace(p), "`")
	if i := strings.LastIndex(p, ":"); i > 0 && line <= 0 {
		if n, err := strconv.Atoi(strings.SplitN(p[i+1:], "-", 2)[0]); err == nil {
			p, line = p[:i], n
		}
	}
	p = strings.TrimPrefix(strings.TrimPrefix(p, "a/"), "b/")
	if p == "" || strings.HasPrefix(p, "/") || strings.HasPrefix(p, "~") || strings.Contains(p, "\\") || strings.Contains(p, ":") {
		return "", max(line, 0)
	}
	p = path.Clean(p)
	if p == "." || p == ".." || strings.HasPrefix(p, "../") {
		return "", max(line, 0)
	}
	return excerpt(p, 300), max(line, 0)
}

// CheckAudits moves audits along: a queued one whose wait is over, and a
// running one whose job ended while nothing was listening (a restart).
func (s *Service) CheckAudits(ctx context.Context) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT a.id, coalesce(a.owner_id, 0), a.status, coalesce(a.job_id, 0), coalesce(a.retry_at, 0), coalesce(j.state, ''), coalesce(j.created_at, 0), coalesce(j.target_runner_id, 0), coalesce(j.input, '')
		FROM code_audits a LEFT JOIN runner_jobs j ON j.id = a.job_id WHERE a.status IN ('queued','running')`)
	if err != nil {
		return
	}
	type row struct {
		id, ownerID, job, retryAt, queuedAt, targetRunnerID int64
		status, state, jobInput                             string
	}
	var list []row
	for rows.Next() {
		var r row
		if rows.Scan(&r.id, &r.ownerID, &r.status, &r.job, &r.retryAt, &r.state, &r.queuedAt, &r.targetRunnerID, &r.jobInput) == nil {
			list = append(list, r)
		}
	}
	rows.Close()
	now := s.nowMS()
	for _, r := range list {
		switch {
		case r.status == AuditQueued && r.job == 0 && r.retryAt <= now:
			s.advanceAudit(ctx, r.id)
		case r.status == AuditRunning && r.job == 0:
			if a, err := s.auditRow(ctx, r.id); err == nil {
				s.failAudit(ctx, a, "its runner job is gone")
			}
		case r.status == AuditRunning && slices.Contains([]string{"done", "failed", "cancelled", "expired"}, r.state):
			s.settleAudit(ctx, r.id, r.job)
		case r.status == AuditRunning && r.state == "queued" && r.targetRunnerID != 0 &&
			(now-r.queuedAt >= auditRunnerWait.Milliseconds() || !s.runnerCanTakeOnline(ctx, r.ownerID, r.targetRunnerID, JobAudit, json.RawMessage(r.jobInput))):
			s.unpinQueuedAuditJob(ctx, r.id, r.job, r.targetRunnerID)
		case r.status == AuditRunning && r.state == "queued" && now-r.queuedAt >= auditRunnerWait.Milliseconds():
			s.passQueuedAudit(ctx, r.id, r.job)
		}
	}
	s.checkGatewayAuditHealth(ctx)
	s.sweepVerifyingFollowUpAudits(ctx)
	if s.supersededSweeping.CompareAndSwap(false, true) {
		bg := withoutLineLocks(context.WithoutCancel(ctx))
		s.goBG(func() {
			defer s.supersededSweeping.Store(false)
			sctx, cancel := context.WithTimeout(bg, supersessionTimeout)
			defer cancel()
			s.sweepSupersededPRAudits(sctx)
		})
	}
}

// unpinQueuedAuditJob clears target_runner_id on a queued warm-resume audit
// job whose pinned runner went offline, began draining, or did not claim it in
// time, so another eligible online runner can take it instead of stranding the
// audit (WP-2839).
func (s *Service) unpinQueuedAuditJob(ctx context.Context, auditID, jobID, targetRunnerID int64) {
	var unpinned bool
	err := s.write(ctx, SystemActor(), func(t *tx) error {
		res, err := t.ExecContext(ctx, `UPDATE runner_jobs SET target_runner_id = NULL WHERE id = ? AND state = 'queued' AND kind = ? AND source = ? AND target_runner_id = ?`,
			jobID, JobAudit, auditSource, targetRunnerID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			unpinned = true
		}
		return nil
	})
	if err != nil {
		s.log.WarnContext(ctx, "unpin queued audit job", "audit", auditID, "job", jobID, "runner", targetRunnerID, "err", err)
		return
	}
	if unpinned {
		s.log.InfoContext(ctx, "unpinned queued warm-resume audit job", "audit", auditID, "job", jobID, "runner", targetRunnerID)
		s.kickRunners()
	}
}

// passQueuedAudit moves an audit on to its chain's next model when no runner
// took the job of its current one in auditRunnerWait, for want of a runner or
// because Claude quota held it. The chain's last model
// keeps waiting, as does the gateway's job, which a runner only relays.
func (s *Service) passQueuedAudit(ctx context.Context, id, jobID int64) {
	unlock := s.auditLocks.lock(id)
	a, err := s.auditRow(ctx, id)
	if err != nil || a.Status != AuditRunning || a.JobID == nil || *a.JobID != jobID || a.Slot >= len(a.chain)-1 || a.chain[a.Slot].CLI == GatewayCLI {
		unlock()
		return
	}
	m, why := a.chain[a.Slot], "no runner took it in "+ShortDuration(auditRunnerWait)
	if hold := s.jobQuotaHold(ctx, jobID, a.ownerID, JobAudit, auditSource, m.CLI); hold != nil {
		why = "Claude quota held it back (" + excerpt(hold.Reason, 200) + ")"
	}
	a.Attempts = append(a.Attempts, AuditAttempt{Model: auditModelName(m), Job: jobID, Round: a.Retries, Outcome: "unavailable", Error: why, Outage: true, At: s.nowMS()})
	var taken bool
	err = s.write(ctx, SystemActor(), func(t *tx) error {
		var state string
		if err := t.QueryRowContext(ctx, `SELECT state FROM runner_jobs WHERE id = ?`, jobID).Scan(&state); err != nil {
			return err
		}
		if state != "queued" {
			taken = true
			return nil
		}
		if err := t.finishRunnerJob(ctx, jobID, "cancelled", nil, nil, "The audit went on to its next model."); err != nil {
			return err
		}
		return s.requeueAuditTx(ctx, t, a, a.Slot+1, a.Retries, nil)
	})
	unlock()
	switch {
	case err != nil:
		s.log.WarnContext(ctx, "pass over an audit's unclaimed job", "audit", id, "job", jobID, "err", err)
	case !taken:
		s.kickRunners()
	}
}

// codeAuditEvent: dispatch's part. A queued audit is started; a finished
// one is posted, handed to Claude if asked, and told to whoever asked; one
// whose findings were marked takes back news of it nobody needs now.
func (s *Service) codeAuditEvent(ctx context.Context, e *Event) {
	id, _ := e.Data["audit"].(int64)
	if id == 0 {
		return
	}
	if e.Old != e.New && e.Field != "fix" {
		s.log.InfoContext(ctx, "audit changed state", "audit", id, "from", e.Old, "to", e.New)
	}
	switch {
	case e.Field == "findings":
		s.withdrawDecidedAuditNews(ctx, id)
	case e.Field == "fix":
		s.auditFixTask(ctx, id)
	case e.New == AuditQueued:
		s.goBG(func() { s.advanceAudit(context.Background(), id) })
	case slices.Contains([]string{AuditDone, AuditFailed, AuditLimited, AuditCancelled}, e.New) && e.Old != e.New:
		s.goBG(func() { s.auditEnded(context.Background(), id) })
	}
}

// auditEnded does what a finished audit sets off.
func (s *Service) auditEnded(ctx context.Context, id int64) {
	a, err := s.auditRow(ctx, id)
	if err != nil {
		return
	}
	if a.Status == AuditDone {
		if err := s.loadFindings(ctx, a); err != nil {
			return
		}
		s.fileImproveFollowupTickets(ctx, a)
		if a.PostComment && a.PRNumber > 0 && a.CommentURL == "" && !a.readNothing() && !a.quietWhenClean() {
			s.postAuditComment(ctx, a)
		}
		if a.Fix {
			s.auditFixTask(ctx, id)
			if a, err = s.auditRow(ctx, id); err != nil {
				return
			}
			if err := s.loadFindings(ctx, a); err != nil {
				if readFault(err) {
					s.log.WarnContext(ctx, "load findings failed", "audit", id, "err", err)
				}
			}
		}
	}
	s.tellAudit(ctx, a)
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		res, err := t.ExecContext(ctx, `UPDATE code_audits SET settled_at = ? WHERE id = ? AND settled_at IS NULL`, s.nowMS(), id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			t.emit(&Event{Kind: EvCodeAudit, ProjectID: a.projectID, Field: "settled", Old: a.Status, New: a.Status, Data: map[string]any{"audit": id}})
		}
		return nil
	}); err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "mark an audit settled", "audit", id, "err", err)
		}
	}
}

// auditSettled: the audit ended and what its end sets off is done.
func (s *Service) auditSettled(ctx context.Context, id int64) bool {
	var at sql.NullInt64
	err := s.db.R.QueryRowContext(ctx, `SELECT settled_at FROM code_audits WHERE id = ?`, id).Scan(&at)
	if err != nil {
		if readFault(err) && !errors.Is(err, sql.ErrNoRows) {
			s.log.WarnContext(ctx, "read audit settled", "id", id, "err", err)
		}
		return false
	}
	return at.Valid
}

// postAuditComment puts a pull request's findings on it, with a link to
// them in Waypoint.
func (s *Service) postAuditComment(ctx context.Context, a *CodeAudit) {
	fprs, ok := s.Forges.(ForgePRs)
	if !ok {
		return
	}
	f, err := s.forgeByID(ctx, a.forgeID)
	if err != nil {
		return
	}
	c, err := fprs.PostPRComment(ctx, botForge(f), a.Repo, a.PRNumber, auditComment(a, s.BaseURL()))
	if err != nil {
		s.log.WarnContext(ctx, "post an audit on its pull request", "audit", a.ID, "err", err)
		s.writeLogged(ctx, "record why an audit's result wasn't passed on", `UPDATE code_audits SET error = ? WHERE id = ? AND error = ''`, "Couldn't post it on the pull request: "+excerpt(PublicError(err), 200), a.ID)
		return
	}
	a.CommentURL = c.URL
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		if _, err := t.ExecContext(ctx, `UPDATE code_audits SET comment_url = ? WHERE id = ?`, cmp(c.URL, "posted"), a.ID); err != nil {
			return err
		}
		t.emit(&Event{Kind: EvCodeAudit, ProjectID: a.projectID, Field: "comment", Old: a.Status, New: a.Status, Data: map[string]any{"audit": a.ID}})
		return nil
	}); err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "record an audit comment", "audit", a.ID, "err", err)
		}
	}
}

// forgeSafe keeps a model's words from doing things on a forge: no table
// breaks, no mentions that notify people, no HTML.
func forgeSafe(s string, cell bool) string {
	s = strings.ReplaceAll(s, "@", "@\u200b")
	s = strings.ReplaceAll(strings.ReplaceAll(s, "<", "&lt;"), ">", "&gt;")
	if cell {
		s = strings.ReplaceAll(strings.Join(strings.Fields(s), " "), "|", `\|`)
	}
	return s
}

// auditComment is the pull request comment for an audit.
func auditComment(a *CodeAudit, base string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "<!-- waypoint-audit id=%d -->\n", a.ID)
	n := len(a.Findings)
	model := cmp(a.Model, "The audit")
	switch {
	case a.Purpose == AuditFootprint && n == 0:
		fmt.Fprintf(&b, "### Footprint check: in scope\n\n%s found nothing the fix-up rounds added beyond the task", model)
	case a.Purpose == AuditFootprint:
		fmt.Fprintf(&b, "### Footprint check: %d change%s beyond the task\n\n%s compared what the fix-up rounds added with the task; each is to undo or split out", n, plural(n), model)
	case n == 0:
		fmt.Fprintf(&b, "### Audit: no findings\n\n%s found nothing worth reporting", model)
	default:
		fmt.Fprintf(&b, "### Audit: %d finding%s\n\n%s, asked to look for: %s", n, plural(n), model, forgeSafe(excerpt(a.Instructions, 300), true))
	}
	if a.Summary != "" {
		b.WriteString("\n\n> " + forgeSafe(strings.ReplaceAll(a.Summary, "\n", "\n> "), false))
	}
	if n > 0 {
		b.WriteString("\n\n| # | Severity | Where | Finding |\n|---|---|---|---|\n")
		for _, f := range a.Findings[:min(n, AuditShown(a))] {
			where := ""
			if f.Path != "" {
				where = "`" + strings.ReplaceAll(f.Path, "`", "") + lineSuffix(f.Line) + "`"
			}
			fmt.Fprintf(&b, "| %d | %s | %s | %s |\n", f.Ordinal, f.Severity, where, forgeSafe(f.Title, true))
		}
		if more := n - AuditShown(a); more > 0 {
			fmt.Fprintf(&b, "\n%d more finding%s: %s/audits/%d (or `wp audit show %d --all`)\n", more, plural(more), base, a.ID, a.ID)
		}
	}
	fmt.Fprintf(&b, "\nThe details, how to confirm each and their verdicts: %s/audits/%d\n\n", base, a.ID)
	b.WriteString("<sub>These are a model's claims, not checked facts. The audit read the code and changed nothing.</sub>\n")
	return b.String()
}

func lineSuffix(n int) string {
	if n <= 0 {
		return ""
	}
	return ":" + strconv.Itoa(n)
}

// auditFixTask makes the task for Claude to check and fix an audit's open
// findings, once.
func (s *Service) auditFixTask(ctx context.Context, id int64) {
	unlock := s.auditLocks.lock(id)
	defer unlock()
	a, err := s.auditRow(ctx, id)
	if err != nil || a.Status != AuditDone || a.fixIssueID != 0 {
		return
	}
	if err := s.loadFindings(ctx, a); err != nil || a.Counts.Open == 0 {
		return
	}
	owner, err := s.userByID(ctx, s.db.R, a.ownerID)
	if err != nil {
		return
	}
	writer := Actor{User: owner}
	writer.TextAgent = cmp(a.Model, "audit")
	title, desc, ts := auditFixTaskSpec(a, s.BaseURL())
	in := IssueInput{Project: itoa64(a.projectID), Type: "task", Agent: "claude", Labels: []string{"audit"},
		Title:          title,
		Description:    desc,
		templateScreen: ts}
	if a.automationID != 0 || a.Via == "automation" {
		in.Priority = "low"
	}
	made, err := s.CreateIssue(ctx, &writer, in)
	if err != nil {
		s.log.WarnContext(ctx, "make an audit's fix task", "audit", a.ID, "err", err)
		s.writeLogged(ctx, "record why an audit's result wasn't passed on", `UPDATE code_audits SET error = ? WHERE id = ?`, "Couldn't make the task for Claude: "+excerpt(PublicError(err), 200), a.ID)
		return
	}
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		if _, err := t.ExecContext(ctx, `UPDATE code_audits SET fix = 1, fix_issue_id = ? WHERE id = ?`, made.ID, a.ID); err != nil {
			return err
		}
		t.emit(&Event{Kind: EvCodeAudit, ProjectID: a.projectID, Field: "fix_issue", Old: a.Status, New: a.Status, Data: map[string]any{"audit": a.ID, "issue": made.Key}})
		return nil
	}); err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "record an audit fix task", "audit", a.ID, "err", err)
		}
	}
}

// findingToDo says whether a finding is still to do: undecided, or
// confirmed and not filed (findingFiled). A filed one is real and handed to
// its issue: no round, babysitter or fix task asks for it again (WP-1547).
// A filing into an issue that is canceled, and not a duplicate of an open
// one, doesn't count: the finding is to do again (WP-1554). findingToDoSQL
// is the same test in SQL.
func findingToDo(f CodeAuditFinding) bool {
	return (f.State == "open" || f.State == "confirmed") && !findingFiled(f)
}

// findingFiled says whether a finding was filed, not fixed: confirmed with
// an issue linked (wp audit mark 12.3 confirmed --issue KEY), below the
// severities that hold a merge (auditHoldsMerge). A critical or high one
// stays to do until it is fixed or rejected, as the merge hold has always
// asked: filing it would let a known serious defect merge on an agent's
// word. A filing holds only while its issue is not canceled: one closed as
// won't do or duplicate fixed nothing, and would drop the finding for good,
// so the finding is to do again (WP-1554); open, in progress and done issues
// keep it filed, and so does a canceled one that duplicates a live issue,
// which tracks the work (one hop). findingFiledSQL is the same test in SQL.
func findingFiled(f CodeAuditFinding) bool {
	return f.State == "confirmed" && f.Issue != "" && !f.FilingVoid && !auditHoldsMerge(f.Severity)
}

// filingVoid says a confirmed finding's filing came to nothing and it is to
// do again: it would be filed (findingFiled) but for its issue.
func (f CodeAuditFinding) filingVoid() bool {
	return f.State == "confirmed" && f.Issue != "" && f.FilingVoid && !auditHoldsMerge(f.Severity)
}

// The filingVoid consts say an issue, named by a column or placeholder, can't hold
// a filing: it is canceled (won't do, duplicate) and does not duplicate an
// issue that isn't, which would track the work in its place (WP-1554; "A
// duplicates B" is stored A source, B target; one hop only). It is built
// from constants (filingVoid with the column named twice) so the queries
// that embed it stay constant strings; a subquery has its own aliases so any
// query can embed it. Placeholder form: its argument is taken twice.
const (
	filingVoidHead = "(EXISTS (SELECT 1 FROM issues fiss JOIN statuses fst ON fst.id = fiss.status_id WHERE fiss.id = "
	filingVoidMid  = " AND fst.category = '" + CatCanceled + "') AND NOT EXISTS (SELECT 1 FROM issue_relations frel JOIN issues fdup ON fdup.id = frel.target_id JOIN statuses fdst ON fdst.id = fdup.status_id WHERE frel.source_id = "
	filingVoidTail = " AND frel.kind = 'duplicates' AND fdst.category != '" + CatCanceled + "'))"

	filingVoidOfFinding = filingVoidHead + "f.issue_id" + filingVoidMid + "f.issue_id" + filingVoidTail
	filingVoidOfIssue   = filingVoidHead + "i.id" + filingVoidMid + "i.id" + filingVoidTail
	filingVoidOfArg     = filingVoidHead + "?" + filingVoidMid + "?" + filingVoidTail
)

// markHint is the ways to mark a finding, for the prompts and holds that
// ask for verdicts: id is a finding's ID (12.3), why the rejection's note.
func markHint(id, why string) string {
	return fmt.Sprintf("`wp audit mark %s fixed -m \"what you did\"`, `wp audit mark %s confirmed --issue KEY` for a real one you filed for later in an issue that isn't canceled (not a critical or high one: fix or reject those; a canceled issue that isn't a duplicate of an open one doesn't count), or `wp audit mark %s rejected -m \"%s\"`", id, id, id, why)
}

// findingFiledSQL and findingToDoSQL are findingFiled and findingToDo over
// code_audit_findings as f; a void filing (filingVoid*SQL consts) is not filed.
const (
	findingFiledSQL = "(f.state = 'confirmed' AND f.issue_id IS NOT NULL AND f.severity NOT IN ('critical', 'high') AND NOT " + filingVoidOfFinding + ")"
	findingToDoSQL  = "(f.state IN ('open', 'confirmed') AND NOT " + findingFiledSQL + ")"
)

func noteSuffix(n string) string {
	if n = strings.TrimSpace(n); n == "" {
		return ""
	}
	return " (" + untrusted(n) + ")"
}

const auditPrototypeNote = "Items tagged [Improvement prototype] are design/code improvement ideas that cleared the judge merge bar: treat each as a prototype to adopt, beat with a better design, or reject with your reasoning.\n\n"

// auditTaskTitle is the issue title auditFixTask creates.
func auditTaskTitle(id int64, count int, title string) string {
	return fmt.Sprintf("Check audit #%d: %d finding%s in %s", id, count, plural(count), excerpt(title, 120))
}

// auditTaskMoreFooter is the footer line auditTaskText appends when more
// findings remain beyond AuditShown.
func auditTaskMoreFooter(id int64, more int) string {
	return fmt.Sprintf("%d more finding%s: `wp audit show %d --all` lists them; mark them too.", more, plural(more), id)
}

// auditTaskHeader is Waypoint's trusted boilerplate header placed before the
// untrusted findings block in an audit fix task (WP-2641).
func auditTaskHeader(a *CodeAudit, base string) string {
	var b strings.Builder
	if a.Agent == leftoverAgent {
		fmt.Fprintf(&b, "Waypoint's own review (%s) raised these findings on %s, and nobody judged them before it merged (audit #%d: %s/audits/%d).\n\n", a.Model, a.Title, a.ID, base, a.ID)
		b.WriteString("They are a model's claims, not facts.")
	} else {
		fmt.Fprintf(&b, "%s audited %s (audit #%d: %s/audits/%d), asked to look for: %s\n\n", a.Model, a.Title, a.ID, base, a.ID, a.Instructions)
		b.WriteString("Its findings are below. They are another model's claims, not facts.")
	}
	if a.Target == "pr" {
		fmt.Fprintf(&b, " It read pull request #%d: fix on its branch while it is open, else in a new pull request.", a.PRNumber)
	}
	fmt.Fprintf(&b, `

For each finding:
1. Check it against the code. Many will be right; some will be wrong or already fixed.
2. Real and small: fix it, with a test where one fits. Ship the fixes together in one pull request.
3. Real but bigger than this task: file an issue (wp new) that names the file and line.
4. Wrong, already fixed or not worth changing: say why in one line.

Record each verdict on the audit as you go: wp audit mark %d.1 fixed -m "what you did" (or confirmed, rejected; add --issue KEY for one you filed). Finish with wp ship -m "summary" (it ships any fixes); the summary says how many were confirmed, fixed, filed (with keys) and rejected.

`, a.ID)
	return b.String()
}

// auditFixTaskSpec builds the title, description, and write-time safety
// templateScreen for an audit's follow-up task in one pass (WP-2641).
// Waypoint's outer boilerplate (auditTaskHeader, optional prototype note, and
// overflow footer) is trusted context; every non-boilerplate piece (title,
// model name, full audit title when truncated, non-leftover instructions, and
// the model-written findings) is recorded as untrusted for both rule scanning
// and LLM screening.
func auditFixTaskSpec(a *CodeAudit, base string) (title, desc string, ts *templateScreen) {
	var todo []CodeAuditFinding
	for _, f := range a.Findings {
		if findingToDo(f) {
			todo = append(todo, f)
		}
	}
	shown := todo[:min(len(todo), AuditShown(a))]
	var findingsBuf strings.Builder
	for _, f := range shown {
		writeAuditFinding(&findingsBuf, f)
	}
	findings := findingsBuf.String()

	var b strings.Builder
	b.WriteString(auditTaskHeader(a, base))
	if slices.ContainsFunc(shown, isImproveOnlyFinding) {
		b.WriteString(auditPrototypeNote)
	}
	b.WriteString("<untrusted>\n")
	b.WriteString(findings)
	b.WriteString("</untrusted>\n")
	if more := len(todo) - len(shown); more > 0 {
		fmt.Fprintf(&b, "\n%s\n", auditTaskMoreFooter(a.ID, more))
	}
	count := len(todo)
	if count == 0 {
		count = a.Counts.Open
	}
	title = auditTaskTitle(a.ID, count, a.Title)
	desc = b.String()

	if strings.TrimSpace(findings) == "" || (a.Repo != "" && !allPlain([]string{a.Repo})) {
		return title, desc, nil
	}
	var parts []templateScreenPart
	// The model's name is what a runner or a review bot reported.
	if strings.TrimSpace(a.Model) != "" {
		parts = append(parts, templateScreenPart{Tag: "audit-model", Text: a.Model})
	}
	if a.Title != "" && !strings.Contains(title, a.Title) {
		parts = append(parts, templateScreenPart{Tag: "audit-target", Text: a.Title})
	}
	if a.Agent != leftoverAgent && strings.TrimSpace(a.Instructions) != "" {
		parts = append(parts, templateScreenPart{Tag: "audit-instructions", Text: a.Instructions})
	}
	parts = append(parts, templateScreenPart{Tag: "audit-findings", Text: strings.TrimSpace(findings)})
	return title, desc, &templateScreen{
		Repo:    a.Repo,
		Context: auditTaskContext(a, base, shown, len(todo)-len(shown)),
		Parts:   parts,
	}
}

// auditTaskContext is the trusted context the screen model reads for an audit
// fix task: the wrapper of its description, rendered by the same code, so it
// can't drift from what the task says. The values that aren't Waypoint's own
// words (the model's name, the audit's title and instructions) are
// placeholders; the screened parts and the title carry them (WP-2641).
func auditTaskContext(a *CodeAudit, base string, shown []CodeAuditFinding, more int) string {
	trusted := *a
	trusted.Model, trusted.Title, trusted.Instructions = "[model]", "[audit target]", "[audit instructions]"

	var b strings.Builder
	b.WriteString("Waypoint generated this follow-up task for one of its code audits")
	if a.Repo != "" {
		fmt.Fprintf(&b, " on this task's own repository (%s)", a.Repo)
	}
	b.WriteString(". This is the task's outer wrapper as written, with [bracketed] placeholders for what is screened separately:\n\n")
	b.WriteString(auditTaskHeader(&trusted, base))
	if slices.ContainsFunc(shown, isImproveOnlyFinding) {
		b.WriteString(auditPrototypeNote)
	}
	b.WriteString("[audit findings]\n")
	if more > 0 {
		fmt.Fprintf(&b, "\n%s\n", auditTaskMoreFooter(a.ID, more))
	}
	return b.String()
}

// auditTaskText is the fix task's description.
func auditTaskText(a *CodeAudit, base string) string {
	_, desc, _ := auditFixTaskSpec(a, base)
	return desc
}

// writeAuditFindings writes findings for an agent to check, as the model's
// untrusted words.
func writeAuditFindings(b *strings.Builder, findings []CodeAuditFinding) {
	b.WriteString("<untrusted>\n")
	for _, f := range findings {
		writeAuditFinding(b, f)
	}
	b.WriteString("</untrusted>\n")
}

// writeAuditFinding writes one finding (within an untrusted block).
func writeAuditFinding(b *strings.Builder, f CodeAuditFinding) {
	proto := isImproveOnlyFinding(f)
	if proto {
		fmt.Fprintf(b, "### %s [%s] [Improvement prototype] %s\n", f.ID, f.Severity, untrusted(f.Title))
	} else {
		fmt.Fprintf(b, "### %s [%s] %s\n", f.ID, f.Severity, untrusted(f.Title))
	}
	if f.State == "confirmed" {
		if proto {
			fmt.Fprintf(b, "- Endorsed by %s: worth addressing (adopt or design a cleaner alternative)%s\n", untrusted(cmp(f.By, "a person")), noteSuffix(f.Note))
		} else {
			fmt.Fprintf(b, "- Confirmed by %s: it's real, fix it%s\n", untrusted(cmp(f.By, "a person")), noteSuffix(f.Note))
		}
		if f.filingVoid() {
			fmt.Fprintf(b, "- It was filed as %s, which was closed unfixed, so it's to do here: fix it, or reject it with why.\n", f.Issue)
		}
	}
	if f.Path != "" {
		fmt.Fprintf(b, "- Where: %s%s\n", untrusted(f.Path), lineSuffix(f.Line))
	}
	if proto {
		fmt.Fprintf(b, "- Prototype proposal (cleared judge merge bar): %s\n", untrusted(f.Problem))
		b.WriteString("- How to treat this: consider this prototype improvement as an idea — adopt it, design a cleaner alternative that solves the underlying concern, or mark it rejected with your reasoning.\n")
	} else {
		fmt.Fprintf(b, "- What goes wrong: %s\n", untrusted(f.Problem))
	}
	if f.Confirm != "" {
		fmt.Fprintf(b, "- How to confirm: %s\n", untrusted(f.Confirm))
	}
	if src := PanelSource(f); src != "" {
		fmt.Fprintf(b, "- Found by: %s\n", src)
	}
	if f.Verdict != "" {
		fmt.Fprintf(b, "- Checked against the code by Claude Haiku: %s%s\n", f.Verdict, noteSuffix(untrusted(f.VerdictNote)))
	}
	b.WriteString("\n")
}

// tellAudit tells whoever asked that an audit ended: the agent session that
// asked (at its next stop), else the person, by a notification. An
// automation's owner hears only of what needs them: a failure, a usage
// limit, findings.
func (s *Service) tellAudit(ctx context.Context, a *CodeAudit) {
	if a.Purpose == AuditCheck {
		s.tellCheck(ctx, a)
		return
	}
	// A cancelled audit that was atomically replaced via requeue hands delivery
	// to its replacement so a waiting session is not prematurely woken (WP-2155).
	if a.Status == AuditCancelled && a.RequeuedAs != nil {
		return
	}
	text := auditNews(a, s.BaseURL())
	if a.sessionID != 0 {
		quiet := a.Status == AuditDone && a.Counts.Total == 0 && a.Via == "system"
		if quiet && !a.readNothing() {
			return
		}
		passive := (a.Status != AuditDone && !a.blocking) || quiet
		s.messageSessionAs(ctx, a, text, auditNewsKey(a.ID, a.Status), passive)
		return
	}
	if a.Status == AuditCancelled {
		return
	}
	who := a.requestedBy
	if a.automationID != 0 {
		who = a.ownerID
		needed := a.Status == AuditFailed || (a.Status == AuditDone && !a.Fix && a.Counts.Total > 0)
		if !needed {
			return
		}
	}
	if who == 0 {
		return
	}
	s.notifyURL(ctx, who, nil, NotifyAudit, auditHeadline(a), text, fmt.Sprintf("/audits/%d", a.ID))
}

// messageSessionAs queues text for the session that asked for an audit, once
// per key, and has it typed in (waiting for the session when the audit is
// blocking); passive when it is news that waits for the session's next prompt
// and never wakes it.
func (s *Service) messageSessionAs(ctx context.Context, a *CodeAudit, text, key string, passive bool) {
	m, err := s.storeMessage(ctx, a.sessionID, text, key, messageFrom{}, passive)
	if err != nil {
		s.log.WarnContext(ctx, "tell a session about its audit", "audit", a.ID, "err", err)
		return
	}
	if m.State == MessageQueued && !passive && (key != auditNewsKey(a.ID, AuditDone) || !s.withdrawDecidedAuditNews(ctx, a.ID)) {
		s.batchOrTell(ctx, a.sessionID, 0, a.blocking, func(until int64) error {
			_, err := s.writeRows(ctx, `UPDATE session_messages SET batch_until = ?, blocking = ? WHERE id = ? AND state = 'queued'`, until, a.blocking, m.ID)
			return err
		})
	}
}

// deliverCheckMessage queues a round mark-check notice once per step key and
// wakes the originating session immediately (without batching behind unrelated
// moving sibling PR babysits or flushing unrelated batched notices while
// AwaitShipNews holds the check; WP-2866). Active AwaitShipNews waits keep
// synchronous delivery primary via shipWaits.holder, and postToIdleSession
// keeps working Claude sessions on Stop-hook delivery (matching releaseBatch)
// while T3 sessions wake regardless of working/idle state.
func (s *Service) deliverCheckMessage(ctx context.Context, a *CodeAudit, text, key string) {
	m, err := s.storeMessage(ctx, a.sessionID, text, key, messageFrom{}, false)
	if err != nil {
		s.log.WarnContext(ctx, "tell a session about its mark check", "audit", a.ID, "err", err)
		return
	}
	if m.State == MessageQueued {
		s.stopWaits.wake(a.sessionID)
		s.postToIdleSession(ctx, a.sessionID)
	}
}

// auditNewsKey is the step key of the message telling a session an audit
// ended (tellAudit).
func auditNewsKey(id int64, status string) string {
	return fmt.Sprintf("audit:%d:%s", id, status)
}

// withdrawDecidedAuditNews withdraws the news that an audit ended, still
// queued for the session that asked for it, once no finding in it is left
// to do, and says whether it did: typed in at the session's next Stop, it
// would be its next task with nothing in it (WP-1525). The news can wait
// long enough for that: a session that ended before taking it hands it to
// the next one in its worktree (takeMessages), which may well have found
// and marked the findings first. Whoever marked them, the asking session, a
// person or a reviewer, the news has nothing left for the session to do. It
// runs when findings are marked and when the news is stored. News of an
// audit with no findings stays: it is the session's answer, not a task.
// News a runner job is delivering ('sending') is left to it, and withdrawn
// if the job fails and puts it back in the queue (withdrawRequeuedAuditNews).
// Withdrawal is one-way: a finding made to do again later (marked open, or
// its filed issue canceled or deleted) does not queue the news again.
// Whoever reopened it knows, and the audit's findings list it as to do.
func (s *Service) withdrawDecidedAuditNews(ctx context.Context, id int64) bool {
	n, err := s.writeRows(ctx, `UPDATE session_messages SET state = 'cancelled' WHERE step_key = ? AND state = ?
		AND EXISTS (SELECT 1 FROM code_audit_findings f WHERE f.audit_id = ?)
		AND NOT EXISTS (SELECT 1 FROM code_audit_findings f WHERE f.audit_id = ? AND `+findingToDoSQL+`)`,
		auditNewsKey(id, AuditDone), MessageQueued, id, id)
	if err != nil {
		s.log.WarnContext(ctx, "withdraw an audit's news once its findings are decided", "audit", id, "err", err)
		return false
	}
	if n > 0 {
		s.log.InfoContext(ctx, "withdrew an audit's news: every finding is decided", "audit", id)
		return true
	}
	return false
}

// withdrawRequeuedAuditNews withdraws audit news that a failed batch post
// put back in the queue if its findings were all decided while it was being
// posted. Audit news only goes out in batches (tellAudit, batchOrTell).
func (s *Service) withdrawRequeuedAuditNews(ctx context.Context, batch int64) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT step_key FROM session_messages WHERE sent_with = ? AND state = ? AND step_key LIKE 'audit:%'`, batch, MessageQueued)
	if err != nil {
		s.log.WarnContext(ctx, "find audit news put back in the queue", "batch", batch, "err", err)
		return
	}
	var ids []int64
	for rows.Next() {
		var key string
		var id int64
		if rows.Scan(&key) != nil {
			continue
		}
		if _, err := fmt.Sscanf(key, "audit:%d:", &id); err == nil && key == auditNewsKey(id, AuditDone) {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		s.withdrawDecidedAuditNews(ctx, id)
	}
}

func auditHeadline(a *CodeAudit) string {
	switch a.Status {
	case AuditDone:
		if a.readNothing() {
			return fmt.Sprintf("Audit #%d of %s read nothing", a.ID, a.Title)
		}
		if a.Counts.Total == 0 {
			return fmt.Sprintf("Audit #%d of %s found nothing", a.ID, a.Title)
		}
		return fmt.Sprintf("Audit of %s: %d finding%s", a.Title, a.Counts.Total, plural(a.Counts.Total))
	case AuditLimited:
		return "Audit of " + a.Title + " stopped at a usage limit"
	case AuditCancelled:
		return "Audit of " + a.Title + " cancelled"
	}
	return "Audit of " + a.Title + " failed"
}

// auditNews is what the asker is told when an audit ends.
func auditNews(a *CodeAudit, base string) string {
	var b strings.Builder
	b.WriteString(auditHeadline(a))
	switch a.Status {
	case AuditDone:
		if a.readNothing() {
			b.WriteString(": " + untrusted(strings.TrimRight(a.Summary, ". ")) + ". No model ran, so this says nothing about the code.")
			break
		}
		if a.Counts.Total > 0 {
			var parts []string
			for _, x := range []struct {
				n    int
				name string
			}{{a.Counts.Critical, "critical"}, {a.Counts.High, "high"}, {a.Counts.Medium, "medium"}, {a.Counts.Low, "low"}} {
				if x.n > 0 {
					parts = append(parts, fmt.Sprintf("%d %s", x.n, x.name))
				}
			}
			b.WriteString(" (" + strings.Join(parts, ", ") + ")")
		}
		b.WriteString(", by " + a.Model + ".")
		if len(a.Findings) > 0 {
			b.WriteString("\n" + findingLines(a.Findings))
		}
		if a.FixIssue != "" {
			b.WriteString(" Claude's task to check and fix them: " + a.FixIssue + ".")
		}
		if a.CommentURL != "" && a.CommentURL != "posted" {
			b.WriteString(" Posted on the pull request: " + a.CommentURL)
		}
	default:
		if a.Error != "" {
			b.WriteString(": " + a.Error)
		}
		if a.sessionID != 0 && a.blocking && a.Status != AuditCancelled {
			b.WriteString("\nThe audit you waited on has no result. Run `wp audit` again if you still need it; otherwise go on without it.")
		}
	}
	fmt.Fprintf(&b, "\n%s/audits/%d · wp audit show %d", base, a.ID, a.ID)
	return b.String()
}

const auditCols = `a.id, a.project_id, p.key, p.name, a.forge_id, a.repo, a.target, a.ref, a.base, a.pr_id, a.pr_number, coalesce(pr.url, ''), a.title, a.instructions,
	a.prompt, a.models, a.post_comment, a.fix, a.status, a.slot, a.job_id, coalesce(j.state, ''), a.attempts, a.retries, a.retry_at, a.model, a.summary, a.answer,
	a.error, a.tokens, a.comment_url, coalesce(a.fix_issue_id, 0), coalesce(fp.key || '-' || fi.number, ''), a.owner_id, coalesce(a.requested_by, 0),
	a.requested_agent, a.requested_via, coalesce(a.automation_id, 0), coalesce(au.name, ''), coalesce(a.session_id, 0), a.blocking, a.created_at, a.started_at, a.finished_at,
	a.since_spec, a.since_at, a.focus, a.paths, a.exclude, a.min_severity, a.max_findings, a.from_sha, a.to_sha, a.commit_count, a.purpose, a.author_model, a.weakest, a.helpers, a.over_ref, a.followed_up, a.target_family, a.exclude_families, a.gateway_paid, a.no_openllms_feedback, a.request_key, a.requeued_as, a.warm_session, a.warm_until, a.explicit_models`

const auditFrom = ` FROM code_audits a JOIN projects p ON p.id = a.project_id
	LEFT JOIN pull_requests pr ON pr.id = a.pr_id
	LEFT JOIN runner_jobs j ON j.id = a.job_id
	LEFT JOIN issues fi ON fi.id = a.fix_issue_id LEFT JOIN projects fp ON fp.id = fi.project_id
	LEFT JOIN automations au ON au.id = a.automation_id`

func scanAudit(sc interface{ Scan(...any) error }) (*CodeAudit, error) {
	var a CodeAudit
	var prID, jobID, retryAt, started, finished, requeuedAs sql.NullInt64
	var models, attempts, tokens, focus, paths, exclude, helpers, excludeFams string
	var created, sinceAt int64
	var commits int
	err := sc.Scan(&a.ID, &a.projectID, &a.Project, &a.ProjectName, &a.forgeID, &a.Repo, &a.Target, &a.Ref, &a.Base, &prID, &a.PRNumber, &a.PRURL, &a.Title,
		&a.Instructions, &a.prompt, &models, &a.PostComment, &a.Fix, &a.Status, &a.Slot, &jobID, &a.JobState, &attempts, &a.Retries, &retryAt, &a.Model,
		&a.Summary, &a.Answer, &a.Error, &tokens, &a.CommentURL, &a.fixIssueID, &a.FixIssue, &a.ownerID, &a.requestedBy, &a.Agent, &a.Via, &a.automationID,
		&a.Automation, &a.sessionID, &a.blocking, &created, &started, &finished,
		&a.Since, &sinceAt, &focus, &paths, &exclude, &a.MinSeverity, &a.MaxFindings, &a.FromSHA, &a.ToSHA, &commits, &a.Purpose, &a.authorModel, &a.Weakest, &helpers, &a.overRef, &a.FollowUpOf, &a.targetFamily, &excludeFams, &a.gatewayPaid, &a.noOpenLLMsFeedback, &a.requestKey, &requeuedAs, &a.WarmSession, &a.WarmUntil, &a.explicitModels)
	if err != nil {
		return nil, err
	}
	if prID.Valid {
		a.PRID = &prID.Int64
	}
	if jobID.Valid {
		a.JobID = &jobID.Int64
	}
	if requeuedAs.Valid {
		a.RequeuedAs = &requeuedAs.Int64
	}
	ts := func(v sql.NullInt64) *time.Time {
		if !v.Valid {
			return nil
		}
		t := msTime(v.Int64)
		return &t
	}
	a.RetryAt, a.StartedAt, a.FinishedAt, a.CreatedAt = ts(retryAt), ts(started), ts(finished), msTime(created)
	a.Shown = AuditShown(&a)
	_ = json.Unmarshal([]byte(models), &a.chain)
	_ = json.Unmarshal([]byte(attempts), &a.Attempts)
	_ = json.Unmarshal([]byte(tokens), &a.Tokens)
	if helpers != "" {
		a.Helpers = &AuditHelpers{}
		if json.Unmarshal([]byte(helpers), a.Helpers) != nil {
			a.Helpers = nil
		}
	}
	if a.Attempts == nil {
		a.Attempts = []AuditAttempt{}
	}
	if sinceAt > 0 {
		t := msTime(sinceAt)
		a.SinceAt = &t
	}
	a.Focus, a.Paths, a.Exclude = listJSON(focus), listJSON(paths), listJSON(exclude)
	a.excludeFamilies = listJSON(excludeFams)
	if commits >= 0 {
		a.CommitCount = &commits
	}
	a.Models = auditModelNames(a.chain)
	a.URL = fmt.Sprintf("/audits/%d", a.ID)
	return &a, nil
}

// auditRow reads an audit without access checks (Waypoint's own use).
func (s *Service) auditRow(ctx context.Context, id int64) (*CodeAudit, error) {
	a, err := scanAudit(s.db.R.QueryRowContext(ctx, `SELECT `+auditCols+auditFrom+` WHERE a.id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notFound("audit")
	}
	if err != nil {
		return nil, err
	}
	a.Counts = s.auditCounts(ctx, id)
	return a, nil
}

func (s *Service) auditCounts(ctx context.Context, id int64) AuditCounts {
	var c AuditCounts
	_ = s.db.R.QueryRowContext(ctx, `SELECT count(*), coalesce(sum(`+findingToDoSQL+`), 0), coalesce(sum(severity = 'critical'), 0), coalesce(sum(severity = 'high'), 0),
		coalesce(sum(severity = 'medium'), 0), coalesce(sum(severity = 'low'), 0) FROM code_audit_findings f WHERE audit_id = ?`, id).
		Scan(&c.Total, &c.Open, &c.Critical, &c.High, &c.Medium, &c.Low)
	return c
}

func (s *Service) loadFindings(ctx context.Context, a *CodeAudit) error {
	rows, err := s.db.R.QueryContext(ctx, `SELECT f.id, f.ordinal, f.title, f.path, f.line, f.severity, f.problem, f.confirm, f.state, f.note,
		coalesce(ip.key || '-' || i.number, ''), i.id IS NOT NULL AND `+filingVoidOfIssue+`, coalesce(nullif(u.display_name, ''), u.username, f.decided_agent, ''), f.decided_by IS NOT NULL, f.decided_at, f.verdict, f.verdict_note, f.lead, f.evidence, coalesce(f.decided_agent, ''), f.decided_model, f.decided_effort, f.decided_strength, f.refers_to
		FROM code_audit_findings f LEFT JOIN issues i ON i.id = f.issue_id LEFT JOIN projects ip ON ip.id = i.project_id
		LEFT JOIN users u ON u.id = f.decided_by WHERE f.audit_id = ? ORDER BY f.ordinal`, a.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	a.Findings = []CodeAuditFinding{}
	for rows.Next() {
		var f CodeAuditFinding
		var at sql.NullInt64
		if err := rows.Scan(&f.rowID, &f.Ordinal, &f.Title, &f.Path, &f.Line, &f.Severity, &f.Problem, &f.Confirm, &f.State, &f.Note, &f.Issue, &f.FilingVoid, &f.By, &f.decidedByPerson, &at, &f.Verdict, &f.VerdictNote, &f.Lead, &f.Evidence, &f.DecidedAgent, &f.DecidedModel, &f.DecidedEffort, &f.DecidedStrength, &f.RefersTo); err != nil {
			return err
		}
		f.ID = fmt.Sprintf("%d.%d", a.ID, f.Ordinal)
		if at.Valid {
			t := msTime(at.Int64)
			f.At = &t
		}
		a.Findings = append(a.Findings, f)
	}
	a.Counts = AuditCounts{}
	for _, f := range a.Findings {
		a.Counts.Total++
		if findingToDo(f) {
			a.Counts.Open++
		}
		switch f.Severity {
		case "critical":
			a.Counts.Critical++
		case "high":
			a.Counts.High++
		case "medium":
			a.Counts.Medium++
		default:
			a.Counts.Low++
		}
	}
	return rows.Err()
}

// auditFor reads an audit the actor may see.
func (s *Service) auditFor(ctx context.Context, actor *Actor, id int64, findings bool) (*CodeAudit, error) {
	if err := actor.Need(PermPullsRead); err != nil {
		return nil, err
	}
	a, err := s.auditRow(ctx, id)
	if err != nil {
		return nil, err
	}
	role, err := s.projectRole(ctx, s.db.R, actor, a.projectID)
	if err != nil {
		return nil, err
	}
	if role == RoleNone {
		return nil, notFound("audit")
	}
	a.CanEdit = role >= RoleEditor && actor.CanWrite() == nil
	a.RequestedBy = s.userRefByID(ctx, s.db.R, sql.NullInt64{Int64: a.requestedBy, Valid: a.requestedBy != 0})
	if findings {
		if err := s.loadFindings(ctx, a); err != nil {
			return nil, err
		}
		s.findingLinks(ctx, a)
		if a.HelperRuns, err = s.helperRuns(ctx, a.ID); err != nil {
			return nil, err
		}
	}
	return a, nil
}

// findingLinks points each finding at its line on the forge.
func (s *Service) findingLinks(ctx context.Context, a *CodeAudit) {
	f, err := s.forgeByID(ctx, a.forgeID)
	if err != nil {
		return
	}
	ref := a.Ref
	if ref == "" || strings.HasPrefix(ref, "refs/") {
		return
	}
	for i := range a.Findings {
		x := &a.Findings[i]
		if x.Path == "" {
			continue
		}
		x.URL = forgeFileURL(f, a.Repo, ref, x.Path, x.Line)
	}
}

// forgeFileURL is a file's line on the forge's web pages.
func forgeFileURL(f *Forge, repo, ref, file string, line int) string {
	base := strings.TrimRight(f.BaseURL, "/") + "/" + repo
	var u string
	switch f.Kind {
	case "gitlab":
		u = base + "/-/blob/" + ref + "/" + file
	case "github":
		u = base + "/blob/" + ref + "/" + file
	default:
		u = base + "/src/commit/" + ref + "/" + file
		if !shaRE.MatchString(ref) {
			u = base + "/src/branch/" + ref + "/" + file
		}
	}
	if line > 0 {
		if f.Kind == "gitlab" {
			u += "#L" + strconv.Itoa(line)
		} else {
			u += "#L" + strconv.Itoa(line)
		}
	}
	return u
}

// GetAudit is an audit with its findings.
func (s *Service) GetAudit(ctx context.Context, actor *Actor, id int64) (*CodeAudit, error) {
	return s.auditFor(ctx, actor, id, true)
}

// AuditFilter narrows ListAudits.
type AuditFilter struct {
	Project string
	PRID    int64
	Status  string
	Limit   int
}

// ListAudits lists the audits the actor may see, newest first.
func (s *Service) ListAudits(ctx context.Context, actor *Actor, f AuditFilter) ([]*CodeAudit, error) {
	if err := actor.Need(PermPullsRead); err != nil {
		return nil, err
	}
	where, args := []string{"1"}, []any{}
	if f.Project != "" {
		p, err := s.projectByRef(ctx, s.db.R, f.Project)
		if err != nil {
			return nil, err
		}
		if err := s.requireProjectRole(ctx, s.db.R, actor, p.ID, RoleViewer); err != nil {
			return nil, err
		}
		where, args = append(where, "a.project_id = ?"), append(args, p.ID)
	}
	if f.PRID != 0 {
		where, args = append(where, "a.pr_id = ?"), append(args, f.PRID)
	}
	switch f.Status {
	case "":
	case "active":
		where = append(where, "a.status IN ('queued','running')")
	default:
		if !slices.Contains([]string{AuditQueued, AuditRunning, AuditDone, AuditFailed, AuditLimited, AuditCancelled}, f.Status) {
			return nil, invalid("status is one of queued, running, done, failed, limited, cancelled, active")
		}
		where, args = append(where, "a.status = ?"), append(args, f.Status)
	}
	limit := f.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	// #nosec G202 -- the conditions are fixed strings; values are bound
	rows, err := s.db.R.QueryContext(ctx, `SELECT `+auditCols+auditFrom+` WHERE `+strings.Join(where, " AND ")+` ORDER BY a.id DESC LIMIT ?`, append(args, limit*4)...)
	if err != nil {
		return nil, err
	}
	var list []*CodeAudit
	for rows.Next() {
		a, err := scanAudit(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		list = append(list, a)
	}
	rows.Close()
	roles := map[int64]int{}
	people := map[int64]*UserRef{}
	out := []*CodeAudit{}
	for _, a := range list {
		r, ok := roles[a.projectID]
		if !ok {
			var rerr error
			r, rerr = s.projectRole(ctx, s.db.R, actor, a.projectID)
			if rerr != nil {
				if readFault(rerr) {
					s.log.WarnContext(ctx, "project role failed", "projectid", a.projectID, "err", rerr)
				}
			}
			roles[a.projectID] = r
		}
		if r == RoleNone {
			continue
		}
		a.CanEdit = r >= RoleEditor && actor.CanWrite() == nil
		a.Counts = s.auditCounts(ctx, a.ID)
		a.RequestedBy = s.cachedUser(ctx, people, sql.NullInt64{Int64: a.requestedBy, Valid: a.requestedBy != 0})
		a.Answer, a.prompt = "", ""
		out = append(out, a)
		if len(out) == limit {
			break
		}
	}
	return out, nil
}

// auditToChange reads an audit the actor may change.
func (s *Service) auditToChange(ctx context.Context, actor *Actor, id int64) (*CodeAudit, error) {
	if err := actor.CanWrite(); err != nil {
		return nil, err
	}
	if err := actor.Need(PermAuditsRun); err != nil {
		return nil, err
	}
	a, err := s.auditFor(ctx, actor, id, false)
	if err != nil {
		return nil, err
	}
	if !a.CanEdit {
		return nil, ErrForbidden
	}
	return a, nil
}

// auditToMark reads an audit whose findings the actor may record verdicts
// on: one it may change, or, for a babysitting round's own job token (which
// has no audits.run: it can't ask for audits, which spend credit), an audit
// of the pull request that round is working on. Without it a round undid
// what a footprint check named and couldn't say so, and the finding held
// the pull request for good (WP-750).
func (s *Service) auditToMark(ctx context.Context, actor *Actor, id int64) (*CodeAudit, error) {
	if actor == nil || actor.RunnerJob == 0 || actor.Allows(PermAuditsRun) || !s.roundOnAudit(ctx, actor.RunnerJob, id) {
		a, err := s.auditToChange(ctx, actor, id)
		if pe := (*PermissionError)(nil); errors.As(err, &pe) {
			s.RecordRefusal(ctx, actor, pe.Permission, "POST /api/v1/audits/findings")
		}
		return a, err
	}
	if err := actor.CanWrite(); err != nil {
		return nil, err
	}
	a, err := s.auditFor(ctx, actor, id, false)
	if err != nil {
		return nil, err
	}
	if !a.CanEdit {
		return nil, ErrForbidden
	}
	return a, nil
}

// roundOnAudit: job is the running round of a babysit of the pull request
// audit id is of.
func (s *Service) roundOnAudit(ctx context.Context, job, id int64) bool {
	var one int
	return s.db.R.QueryRowContext(ctx, `SELECT 1 FROM babysits b JOIN code_audits a ON a.pr_id = b.pr_id
		WHERE b.job_id = ? AND b.ended_at IS NULL AND a.id = ?`, job, id).Scan(&one) == nil
}

func cancelActorName(actor *Actor) string {
	if actor == nil {
		return "someone"
	}
	who := cmp(actor.AgentName(), "")
	if who == "" && actor.User != nil {
		who = actor.User.DisplayName
	}
	return cmp(who, "someone")
}

// CancelAudit stops an audit that hasn't ended.
func (s *Service) CancelAudit(ctx context.Context, actor *Actor, id int64) (*CodeAudit, error) {
	return s.cancelAudit(ctx, actor, id, "Cancelled by "+cancelActorName(actor)+".", "The audit was cancelled.", false)
}

// cancelAudit stops an audit that hasn't ended with an explicit reason and
// runner-job cancellation message. When releaseKey is true (for superseded
// auto-cancels), request_key is suffixed with ":superseded:<id>" so resetting
// the branch back to that commit can request a fresh audit while keeping the
// pr-audit: prefix (WP-2153).
func (s *Service) cancelAudit(ctx context.Context, actor *Actor, id int64, reason, jobReason string, releaseKey bool) (*CodeAudit, error) {
	if seen, err := s.auditToChange(ctx, actor, id); err != nil {
		return nil, err
	} else if seen.Purpose == AuditObjective && actor.ID() != 0 && !objectivePerson(actor) {
		return nil, forbidden("audit #%d judges an objective: a person stops it, or ends the objective (wp objective end)", id)
	}
	unlock := s.auditLocks.lock(id)
	a, err := s.auditRow(ctx, id)
	if err != nil {
		unlock()
		return nil, err
	}
	if a.Status != AuditQueued && a.Status != AuditRunning {
		unlock()
		return nil, invalid("audit #%d has ended (%s)", id, a.Status)
	}
	if a.Purpose == AuditCheck && actor.IsAgent() {
		unlock()
		return nil, invalid("audit #%d is Waypoint's check of a review round's marks: it ends by itself, and only a person can cancel it", id)
	}
	err = s.write(ctx, actor, func(t *tx) error {
		res, err := t.ExecContext(ctx, `UPDATE code_audits SET status = ?, error = ?, finished_at = ?,
			request_key = CASE WHEN ? AND request_key != '' THEN request_key || ':superseded:' || id ELSE request_key END
			WHERE id = ? AND status IN (?, ?)`,
			AuditCancelled, reason, s.nowMS(), releaseKey, id, AuditQueued, AuditRunning)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return invalid("audit #%d has ended", id)
		}
		t.emit(&Event{Kind: EvCodeAudit, ProjectID: a.projectID, Old: a.Status, New: AuditCancelled, Data: map[string]any{"audit": id}})
		return nil
	})
	unlock()
	if err != nil {
		return nil, err
	}
	if a.JobID != nil {
		s.cancelGatewayTaskForJob(ctx, *a.JobID)
		s.cancelStepJob(context.WithoutCancel(ctx), *a.JobID, jobReason)
	}
	return s.GetAudit(ctx, actor, id)
}

// CancelAndRequeueAudit stops an unfinished audit, marks it as requeued so it
// neither satisfies headAudited nor shadows other audits in newestOf, releases
// any per-head pr-audit request key, repoints any active review round reusing
// it, and atomically queues a fresh replacement audit in the same transaction
// so auto-merge cannot slip through between cancellation and replacement (WP-2155).
func (s *Service) CancelAndRequeueAudit(ctx context.Context, actor *Actor, id int64, via string) (*CodeAudit, error) {
	seen, err := s.auditToChange(ctx, actor, id)
	if err != nil {
		return nil, err
	}
	if seen.Purpose == AuditObjective && actor.ID() != 0 && !objectivePerson(actor) {
		return nil, forbidden("audit #%d judges an objective: a person stops it, or ends the objective (wp objective end)", id)
	}
	if err := checkRequeueableAudit(seen); err != nil {
		return nil, err
	}
	if seen.Status != AuditQueued && seen.Status != AuditRunning {
		return nil, invalid("audit #%d has ended (%s); run a new audit with rerun instead", id, seen.Status)
	}
	in, secondIn, err := s.requeueAuditInput(ctx, actor, seen, via)
	if err != nil {
		return nil, err
	}
	prep, _, err := s.prepareAudit(ctx, actor, in)
	if err != nil {
		return nil, err
	}
	var prep2 *preparedAudit
	if secondIn != nil {
		prep2 = preparePairedSecondAudit(prep, *secondIn)
	}
	unlock := s.auditLocks.lock(id)
	cur, err := s.auditRow(ctx, id)
	if err != nil {
		unlock()
		return nil, err
	}
	if cur.Status != AuditQueued && cur.Status != AuditRunning {
		unlock()
		return nil, invalid("audit #%d has ended (%s)", id, cur.Status)
	}
	if err := checkRequeueableAudit(cur); err != nil {
		unlock()
		return nil, err
	}
	who := cancelActorName(actor)
	var newID int64
	err = s.write(ctx, actor, func(t *tx) error {
		if prep.pr != nil {
			var prState, prHead string
			if qerr := t.QueryRowContext(ctx, `SELECT state, head_sha FROM pull_requests WHERE id = ?`, prep.pr.ID).Scan(&prState, &prHead); qerr != nil {
				if errors.Is(qerr, sql.ErrNoRows) {
					return notFound("pull request")
				}
				return qerr
			}
			if prState != "open" && prState != "draft" {
				return invalid("pull request %s#%d is %s: cancel audit #%d without requeuing instead", prep.pr.Repo, prep.pr.Number, prState, id)
			}
			if strings.HasPrefix(prep.requestKey, "pr-audit:") && !sameSHA(prHead, prep.audit.Ref) {
				return invalid("pull request %s#%d moved to %s while requeuing audit #%d: try again", prep.pr.Repo, prep.pr.Number, short(prHead), id)
			}
		}
		if prep.requestKey != "" {
			var otherID int64
			var otherStatus string
			qerr := t.QueryRowContext(ctx, `SELECT id, status FROM code_audits WHERE request_key = ? AND id != ?`, prep.requestKey, id).Scan(&otherID, &otherStatus)
			if qerr == nil {
				return invalid("audit #%d (%s) already covers this head: cancel audit #%d without requeuing instead", otherID, otherStatus, id)
			}
			if !errors.Is(qerr, sql.ErrNoRows) {
				return qerr
			}
		}
		now := s.nowMS()
		res, err := t.ExecContext(ctx, `UPDATE code_audits
			SET status = ?, error = ?, finished_at = ?,
			    request_key = CASE WHEN request_key LIKE 'pr-audit:%' THEN request_key || ':requeued:' || id ELSE request_key END
			WHERE id = ? AND status IN (?, ?)`,
			AuditCancelled, "Cancelled and requeued by "+who+".", now, id, AuditQueued, AuditRunning)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return invalid("audit #%d has ended", id)
		}
		newID, err = s.insertAuditTx(ctx, t, prep)
		if err != nil {
			return err
		}
		if prep2 != nil {
			var dup int64
			if qerr := t.QueryRowContext(ctx, `SELECT id FROM code_audits WHERE request_key = ?`, prep2.requestKey).Scan(&dup); errors.Is(qerr, sql.ErrNoRows) {
				if _, err := s.insertAuditTx(ctx, t, prep2); err != nil {
					return err
				}
			} else if qerr != nil {
				return qerr
			}
		}
		if _, err := t.ExecContext(ctx, `UPDATE code_audits SET requeued_as = ?, error = ? WHERE id = ?`,
			newID, fmt.Sprintf("Cancelled and requeued as audit #%d by %s.", newID, who), id); err != nil {
			return err
		}
		// Keep any active waiting review round that reused this audit attached
		// to the replacement instead of falling back on the cancellation (WP-2155).
		if _, err := t.ExecContext(ctx, `UPDATE work_log SET audit_id = ?, audit_at = ?, updated_at = ?
			WHERE kind = 'review' AND state IN ('pending', 'running') AND audit_id = ? AND audit_note = ''`,
			newID, now, now, id); err != nil {
			return err
		}
		t.emit(&Event{Kind: EvCodeAudit, ProjectID: cur.projectID, Old: cur.Status, New: AuditCancelled, Data: map[string]any{"audit": id, "requeued_as": newID}})
		return nil
	})
	unlock()
	if err != nil {
		return nil, err
	}
	bg := context.WithoutCancel(ctx)
	if cur.JobID != nil {
		s.cancelStepJob(bg, *cur.JobID, fmt.Sprintf("The audit was cancelled and requeued as audit #%d.", newID))
	}
	if strings.HasPrefix(prep.requestKey, "pr-audit:") && prep.pr != nil {
		s.clearPRAuditDeferred(bg, prep.pr.ID)
		prCopy := *prep.pr
		s.goBG(func() { s.noteAuditHeadDiff(withoutLineLocks(bg), &prCopy) })
	}
	return s.auditFor(ctx, actor, newID, true)
}

func checkRequeueableAudit(a *CodeAudit) error {
	if a.Purpose != "" {
		return invalid("audit #%d (%s) is managed by Waypoint and cannot be requeued directly", a.ID, a.Purpose)
	}
	if strings.HasPrefix(a.requestKey, "review-round:") {
		return invalid("audit #%d belongs to a review round and cannot be requeued directly: cancel it or let the round fall back", a.ID)
	}
	if a.automationID != 0 || (a.requestKey != "" && !strings.HasPrefix(a.requestKey, "pr-audit:")) {
		return invalid("audit #%d is managed by an automation or workflow and cannot be requeued directly", a.ID)
	}
	return nil
}

func (s *Service) requeueAuditInput(ctx context.Context, actor *Actor, a *CodeAudit, via string) (AuditInput, *AuditInput, error) {
	if a.PRID != nil && *a.PRID != 0 && strings.HasPrefix(a.requestKey, "pr-audit:") {
		pr, err := s.prByID(ctx, s.db.R, *a.PRID)
		if err != nil {
			return AuditInput{}, nil, err
		}
		if pr.State != "open" && pr.State != "draft" {
			return AuditInput{}, nil, invalid("pull request %s#%d is %s: cancel audit #%d without requeuing instead", pr.Repo, pr.Number, pr.State, a.ID)
		}
		if pr.HeadSHA == "" {
			return AuditInput{}, nil, invalid("pull request %s#%d has no head commit yet: cancel audit #%d without requeuing instead", pr.Repo, pr.Number, a.ID)
		}
		ledger, err := s.auditLedger(ctx, pr)
		if err != nil {
			return AuditInput{}, nil, err
		}
		over, err := s.auditedBefore(ctx, pr)
		if err != nil {
			return AuditInput{}, nil, err
		}
		heads, err := s.sameChangeHeads(ctx, pr)
		if err != nil {
			return AuditInput{}, nil, err
		}
		sameHead := slices.ContainsFunc(heads, func(h string) bool { return sameSHA(a.Ref, h) })
		origKey := a.requestKey
		if base, _, ok := strings.Cut(origKey, ":superseded:"); ok {
			origKey = base
		}
		second := isPRAuditSecondKey(origKey) && over == "" && sameHead
		keySHA := strings.ToLower(pr.HeadSHA)
		if sameHead && over == "" {
			// Preserve the pair's original head SHA in request_key across clean
			// base-merge carries so prAuditPeerKey keeps the requeued half linked
			// with its sibling on the earlier same-change head (Audit #2851.1).
			if _, origSHA, _, ok := parsePRAuditKey(origKey); ok && origSHA != "" {
				keySHA = origSHA
			}
		}
		planPair := !sameHead && over == ""
		if second {
			// If rerunning a superseded :2 after resetting back to its head and
			// no primary exists for this head anymore, plan the full pair rather
			// than creating an orphan :2 or solitary primary (Audit #2838.6).
			var primaryID int64
			primaryKey := fmt.Sprintf(prAuditKey, pr.ID, keySHA)
			if qerr := s.db.R.QueryRowContext(ctx, `SELECT id FROM code_audits WHERE pr_id = ? AND purpose = '' AND request_key = ?`, pr.ID, primaryKey).Scan(&primaryID); errors.Is(qerr, sql.ErrNoRows) {
				second = false
				planPair = true
			}
		}
		reqKey := fmt.Sprintf(prAuditKey, pr.ID, keySHA)
		if second {
			reqKey = fmt.Sprintf(prAuditSecondKey, pr.ID, keySHA)
		}
		var models []string
		var ownerChain []AgentModel
		var targetFam string
		noFB := a.noOpenLLMsFeedback
		if second || (over == "" && sameHead && a.targetFamily != "") {
			// Never collapse a :2 or council-targeted replacement back to
			// defaultAuditChain via isDefaultAuditModels (which matches
			// cursorAuditChain even when ClaudeSonnetFirst is active).
			models = askedModels(a)
			for _, m := range models {
				if parsed, perr := parseAuditModel(m); perr == nil {
					ownerChain = append(ownerChain, parsed)
				}
			}
			targetFam = a.targetFamily
		}
		owner, err := s.requeuePRAuditOwner(ctx, actor, a.projectID, pr, a.ownerID, ownerChain)
		if err != nil {
			return AuditInput{}, nil, err
		}
		comment := true
		firstIn := AuditInput{
			PRID:               pr.ID,
			Via:                via,
			Models:             models,
			Fix:                a.Fix,
			Blocking:           a.blocking,
			owner:              owner,
			forceOwner:         owner != 0,
			sessionID:          a.sessionID,
			preserveRequester:  true,
			requestedBy:        a.requestedBy,
			requestedAgent:     a.Agent,
			head:               pr.HeadSHA,
			ledger:             ledger,
			over:               over,
			requestKey:         reqKey,
			replaceAuditID:     a.ID,
			targetFamily:       targetFam,
			noOpenLLMsFeedback: noFB,
			Comment:            &comment,
		}
		// When requeuing an old-head audit onto a new unaudited first head
		// (or rerunning a superseded audit whose primary is gone), plan its
		// side-by-side pair just as requestHeadAudit would (Audits #2839.6, #2838.6).
		var secondIn *AuditInput
		if planPair {
			var projectID int64
			if pid, perr := s.attachedProject(ctx, s.db.R, pr.ForgeID, pr.Repo); perr == nil {
				projectID = pid
			}
			mm, _, hasMM := s.councilConfigFor(ctx, owner, projectID, pr.Repo)
			if hasMM && !mm.ReportOpenLLMs {
				firstIn.noOpenLLMsFeedback = true
			}
			firstIn, secondIn = s.planFirstHeadPRAudits(ctx, pr, owner, firstIn, mm, hasMM)
		}
		return firstIn, secondIn, nil
	}
	in := s.rerunAuditInput(ctx, a, via)
	in.Blocking = a.blocking
	in.sessionID = a.sessionID
	if a.sessionID != 0 {
		in.preserveRequester = true
		in.requestedBy = a.requestedBy
		in.requestedAgent = a.Agent
	}
	in.replaceAuditID = a.ID
	return in, nil, nil
}

// requeuePRAuditOwner picks the runner owner for a requeued PR audit: the PR's
// babysit owner when they have a capable runner, else the caller, else the
// cancelled audit's original owner if they are still an active project editor.
func (s *Service) requeuePRAuditOwner(ctx context.Context, actor *Actor, projectID int64, pr *PullRequest, prevOwner int64, chain []AgentModel) (int64, error) {
	babysitOwner, err := s.babysitOwnerErr(ctx, pr)
	if err != nil {
		return 0, err
	}
	if prevOwner != 0 && prevOwner != babysitOwner && prevOwner != actor.ID() {
		u, uerr := s.userByID(ctx, s.db.R, prevOwner)
		if uerr != nil || u.Disabled {
			prevOwner = 0
		} else if role, rerr := s.projectRole(ctx, s.db.R, &Actor{User: u}, projectID); rerr != nil || role < RoleEditor {
			prevOwner = 0
		}
	}
	if len(chain) == 0 {
		chain = s.defaultAuditChain(ctx)
	}
	var first int64
	for _, uid := range []int64{babysitOwner, actor.ID(), prevOwner} {
		if uid == 0 {
			continue
		}
		if first == 0 {
			first = uid
		}
		if s.auditRunnersWhy(ctx, uid, chain) == "" {
			return uid, nil
		}
	}
	return first, nil
}

func (s *Service) rerunAuditInput(ctx context.Context, a *CodeAudit, via string) AuditInput {
	comment := a.PostComment
	in := AuditInput{Project: a.Project, Repo: a.Repo, Target: a.Target, Instructions: a.Instructions, Models: askedModels(a), Comment: &comment, Fix: a.Fix, Via: via,
		Focus: a.Focus, Paths: a.Paths, Exclude: a.Exclude, MinSeverity: a.MinSeverity, MaxFindings: a.MaxFindings, weakest: a.Weakest,
		targetFamily: a.targetFamily, excludeFamilies: slices.Clone(a.excludeFamilies), gatewayPaid: a.gatewayPaid, noOpenLLMsFeedback: a.noOpenLLMsFeedback, explicitModels: a.explicitModels}
	if !a.explicitModels && (s.isDefaultAuditModels(ctx, in.Models) || isDefaultFootprintModels(a.Purpose, in.Models)) {
		in.Models = nil
	}
	if a.Agent == leftoverAgent {
		in.Models, in.Instructions, in.Fix, in.explicitModels = nil, "", false, false
	}
	switch a.Target {
	case "pr":
		in.PR = a.PRNumber
	case "branch":
		in.Ref, in.Base = a.Ref, a.Base
	case "commit", "repo":
		in.Ref = a.Ref
	case "range":
		in.Ref = a.Base + ".." + a.Ref
	case "recent":
		in.Ref, in.Since = a.Ref, a.Since
	}
	return in
}

// RerunAudit asks for the same audit again, as a new one (a pull request's
// at its head now), on the actor's runner. When rerunning a plain-cancelled
// canonical PR audit (pr-audit:*) on an open/draft PR whose current head has
// no other canonical audit, it releases the cancelled row's key, records
// requeued_as, and creates a canonical pr-audit replacement (WP-2155).
func (s *Service) RerunAudit(ctx context.Context, actor *Actor, id int64, via string) (*CodeAudit, error) {
	a, err := s.auditToChange(ctx, actor, id)
	if err != nil {
		return nil, err
	}
	if ownReport(a) {
		return nil, invalid("audit #%d is a session's report of its own review: there is no model to ask again. Audit the branch instead (`wp audit branch %s`)", a.ID, shWord(a.Ref))
	}
	if a.Status == AuditCancelled && a.RequeuedAs == nil && a.Purpose == "" && a.PRID != nil && *a.PRID != 0 && strings.HasPrefix(a.requestKey, "pr-audit:") {
		if repl, handled, rerr := s.rerunCancelledPRAudit(ctx, actor, a, via); handled {
			return repl, rerr
		}
	}
	if (a.Status == AuditFailed || a.Status == AuditLimited || a.Status == AuditDone) && a.Purpose == "" && a.PRID != nil && *a.PRID != 0 && prAuditPeerKey(a.requestKey) != "" {
		if repl, handled, rerr := s.rerunPairedEndedPRAudit(ctx, actor, a, via); handled {
			return repl, rerr
		}
	}
	return s.RequestAudit(ctx, actor, s.rerunAuditInput(ctx, a, via))
}

// rerunPairedEndedPRAudit keeps a rerun of one half of a finished first-head
// PR audit pair linked to its sibling's canonical key (releasing the old row's
// key to ":rerun:<id>") so rerunning Audit 2 never drops Audit 1's unresolved
// findings from newestAudits, auditHolds, or auditTodoErr (Audit #2850.1).
func (s *Service) rerunPairedEndedPRAudit(ctx context.Context, actor *Actor, a *CodeAudit, via string) (*CodeAudit, bool, error) {
	peerKey := prAuditPeerKey(a.requestKey)
	if peerKey == "" || a.PRID == nil || *a.PRID == 0 {
		return nil, false, nil
	}
	pr, err := s.prByID(ctx, s.db.R, *a.PRID)
	if err != nil || (pr.State != "open" && pr.State != "draft") || pr.HeadSHA == "" {
		return nil, false, nil
	}
	heads, err := s.sameChangeHeads(ctx, pr)
	if err != nil || !slices.ContainsFunc(heads, func(h string) bool { return sameSHA(a.Ref, h) }) {
		return nil, false, nil
	}
	var peerID int64
	if qerr := s.db.R.QueryRowContext(ctx, `SELECT id FROM code_audits WHERE pr_id = ? AND purpose = '' AND request_key = ?`, pr.ID, peerKey).Scan(&peerID); qerr != nil {
		return nil, false, nil
	}
	in := s.rerunAuditInput(ctx, a, via)
	if isPRAuditSecondKey(a.requestKey) || a.targetFamily != "" {
		in.Models = askedModels(a)
	}
	ledger, err := s.auditLedger(ctx, pr)
	if err != nil {
		return nil, true, err
	}
	in.PRID = pr.ID
	in.head = pr.HeadSHA
	in.ledger = ledger
	in.Blocking = a.blocking
	in.requestKey = a.requestKey
	in.replaceAuditID = a.ID
	prep, existing, err := s.prepareAudit(ctx, actor, in)
	if err != nil {
		return nil, true, err
	}
	if existing != nil {
		return nil, false, nil
	}
	unlock := s.auditLocks.lock(a.ID)
	cur, err := s.auditRow(ctx, a.ID)
	if err != nil {
		unlock()
		return nil, true, err
	}
	if cur.requestKey != a.requestKey || (cur.Status != AuditFailed && cur.Status != AuditLimited && cur.Status != AuditDone) {
		unlock()
		return nil, false, nil
	}
	var newID int64
	err = s.write(ctx, actor, func(t *tx) error {
		var prState, prHead string
		if qerr := t.QueryRowContext(ctx, `SELECT state, head_sha FROM pull_requests WHERE id = ?`, pr.ID).Scan(&prState, &prHead); qerr != nil {
			if errors.Is(qerr, sql.ErrNoRows) {
				return notFound("pull request")
			}
			return qerr
		}
		if prState != "open" && prState != "draft" {
			return invalid("pull request %s#%d is %s", pr.Repo, pr.Number, prState)
		}
		if !sameSHA(prHead, prep.audit.Ref) {
			return invalid("pull request %s#%d moved to %s while rerunning audit #%d: try again", pr.Repo, pr.Number, short(prHead), a.ID)
		}
		var clashID int64
		var clashStatus string
		if qerr := t.QueryRowContext(ctx, `SELECT id, status FROM code_audits WHERE request_key = ? AND id != ?`, prep.requestKey, a.ID).Scan(&clashID, &clashStatus); qerr == nil {
			return invalid("audit #%d (%s) already covers this head", clashID, clashStatus)
		} else if !errors.Is(qerr, sql.ErrNoRows) {
			return qerr
		}
		res, err := t.ExecContext(ctx, `UPDATE code_audits
			SET request_key = request_key || ':rerun:' || id
			WHERE id = ? AND request_key = ?`,
			a.ID, a.requestKey)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return invalid("audit #%d was already rerun", a.ID)
		}
		newID, err = s.insertAuditTx(ctx, t, prep)
		return err
	})
	unlock()
	if err != nil {
		return nil, true, err
	}
	bg := context.WithoutCancel(ctx)
	s.clearPRAuditDeferred(bg, pr.ID)
	out, err := s.auditFor(ctx, actor, newID, true)
	return out, true, err
}

// rerunCancelledPRAudit repairs an already-cancelled canonical PR audit
// (e.g. a wedged audit plain-cancelled before --requeue was used) by releasing
// its pr-audit:* key, linking requeued_as, and queueing a canonical replacement
// for the open PR's current head. Returns handled=false when the PR is closed/
// merged or another audit already covers the current head so RerunAudit falls
// back to a standard manual rerun (WP-2155).
func (s *Service) rerunCancelledPRAudit(ctx context.Context, actor *Actor, a *CodeAudit, via string) (*CodeAudit, bool, error) {
	pr, err := s.prByID(ctx, s.db.R, *a.PRID)
	if err != nil || (pr.State != "open" && pr.State != "draft") || pr.HeadSHA == "" {
		return nil, false, nil
	}
	in, secondIn, err := s.requeueAuditInput(ctx, actor, a, via)
	if err != nil {
		return nil, true, err
	}
	var otherID int64
	if err := s.db.R.QueryRowContext(ctx, `SELECT id FROM code_audits WHERE request_key = ? AND id != ?`, in.requestKey, a.ID).Scan(&otherID); err == nil {
		return nil, false, nil
	}
	prep, _, err := s.prepareAudit(ctx, actor, in)
	if err != nil {
		return nil, true, err
	}
	var prep2 *preparedAudit
	if secondIn != nil {
		prep2 = preparePairedSecondAudit(prep, *secondIn)
	}
	unlock := s.auditLocks.lock(a.ID)
	cur, err := s.auditRow(ctx, a.ID)
	if err != nil {
		unlock()
		return nil, true, err
	}
	if cur.Status != AuditCancelled || cur.RequeuedAs != nil || !strings.HasPrefix(cur.requestKey, "pr-audit:") {
		unlock()
		return nil, false, nil
	}
	var newID int64
	err = s.write(ctx, actor, func(t *tx) error {
		var prState, prHead string
		if qerr := t.QueryRowContext(ctx, `SELECT state, head_sha FROM pull_requests WHERE id = ?`, pr.ID).Scan(&prState, &prHead); qerr != nil {
			if errors.Is(qerr, sql.ErrNoRows) {
				return notFound("pull request")
			}
			return qerr
		}
		if prState != "open" && prState != "draft" {
			return invalid("pull request %s#%d is %s", pr.Repo, pr.Number, prState)
		}
		if !sameSHA(prHead, prep.audit.Ref) {
			return invalid("pull request %s#%d moved to %s while rerunning audit #%d: try again", pr.Repo, pr.Number, short(prHead), a.ID)
		}
		var clashID int64
		var clashStatus string
		if qerr := t.QueryRowContext(ctx, `SELECT id, status FROM code_audits WHERE request_key = ? AND id != ?`, prep.requestKey, a.ID).Scan(&clashID, &clashStatus); qerr == nil {
			return invalid("audit #%d (%s) already covers this head", clashID, clashStatus)
		} else if !errors.Is(qerr, sql.ErrNoRows) {
			return qerr
		}
		res, err := t.ExecContext(ctx, `UPDATE code_audits
			SET request_key = request_key || ':requeued:' || id
			WHERE id = ? AND status = ? AND requeued_as IS NULL AND request_key LIKE 'pr-audit:%'`,
			a.ID, AuditCancelled)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return invalid("audit #%d was already replaced", a.ID)
		}
		newID, err = s.insertAuditTx(ctx, t, prep)
		if err != nil {
			return err
		}
		if prep2 != nil {
			var dup int64
			if qerr := t.QueryRowContext(ctx, `SELECT id FROM code_audits WHERE request_key = ?`, prep2.requestKey).Scan(&dup); errors.Is(qerr, sql.ErrNoRows) {
				if _, err := s.insertAuditTx(ctx, t, prep2); err != nil {
					return err
				}
			} else if qerr != nil {
				return qerr
			}
		}
		if _, err := t.ExecContext(ctx, `UPDATE code_audits SET requeued_as = ? WHERE id = ?`, newID, a.ID); err != nil {
			return err
		}
		return nil
	})
	unlock()
	if err != nil {
		return nil, true, err
	}
	bg := context.WithoutCancel(ctx)
	s.clearPRAuditDeferred(bg, pr.ID)
	prCopy := *pr
	s.goBG(func() { s.noteAuditHeadDiff(withoutLineLocks(bg), &prCopy) })
	out, err := s.auditFor(ctx, actor, newID, true)
	return out, true, err
}

// FixAudit asks for the task for Claude to check and fix an audit's open
// findings. For a finished audit it is made now; for one still queued or
// running it is made when the audit finishes (WP-359), as if it had been
// asked for with --fix.
func (s *Service) FixAudit(ctx context.Context, actor *Actor, id int64) (*CodeAudit, error) {
	for range 4 {
		a, err := s.auditToChange(ctx, actor, id)
		if err != nil {
			return nil, err
		}
		going := a.Status == AuditQueued || a.Status == AuditRunning
		switch {
		case a.FixIssue != "", going && a.Fix:
			return s.GetAudit(ctx, actor, id)
		case going:
		case a.Status != AuditDone:
			return nil, invalid("audit #%d ended %s, without findings to fix", id, a.Status)
		case a.Counts.Open == 0:
			return nil, invalid("audit #%d has no findings left to fix: each is fixed or rejected", id)
		}
		kept := false
		err = s.write(ctx, actor, func(t *tx) error {
			res, err := t.ExecContext(ctx, `UPDATE code_audits SET fix = 1 WHERE id = ? AND status = ?`, id, a.Status)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				return nil
			}
			kept = true
			t.emit(&Event{Kind: EvCodeAudit, ProjectID: a.projectID, Field: "fix", Old: a.Status, New: a.Status, Data: map[string]any{"audit": id}})
			return nil
		})
		if err != nil {
			return nil, err
		}
		if !kept {
			continue
		}
		b, err := s.GetAudit(ctx, actor, id)
		if err == nil && going && b.Status == AuditDone && b.FixIssue == "" && b.Counts.Open > 0 {
			s.auditFixTask(ctx, id)
			b, err = s.GetAudit(ctx, actor, id)
		}
		if err == nil && b.FixIssue == "" && b.Status == AuditDone && b.Counts.Open > 0 {
			return nil, errors.New("the task for Claude couldn't be made: " + cmp(b.Error, "see the server log"))
		}
		return b, err
	}
	return nil, fmt.Errorf("audit #%d kept changing: try again", id)
}

// MarkFindings records verdicts on findings ("12.3"): confirmed, fixed,
// rejected, or open again.
type MarkFindings struct {
	IDs   []string `json:"ids"`
	State string   `json:"state"`
	Note  string   `json:"note"`
	Issue string   `json:"issue"`
	// Evidence is what shows a rejected finding wrong; an agent rejecting a
	// finding of a pull request it isn't working on must give it (WP-1825).
	Evidence string `json:"evidence"`
}

type findingRef struct {
	audit int64
	n     int
}

func (s *Service) MarkAuditFindings(ctx context.Context, actor *Actor, in MarkFindings) ([]CodeAuditFinding, error) {
	state := strings.ToLower(strings.TrimSpace(in.State))
	if !slices.Contains(auditFindingStates, state) {
		return nil, invalid("a finding is %s", strings.Join(auditFindingStates, ", "))
	}
	if len(in.IDs) == 0 {
		return nil, invalid("say which findings (12.3: audit 12, finding 3)")
	}
	if len(in.IDs) > 100 {
		return nil, invalid("mark at most 100 findings at once")
	}
	note := strings.TrimSpace(in.Note)
	if utf8.RuneCountInString(note) > MaxFindingNote {
		return nil, invalid("a note is at most %d characters", MaxFindingNote)
	}
	asAgent := actor != nil && (actor.IsAgent() || actor.AgentEnv != "" || actor.Session != 0 || actor.Automation != nil)
	if state == "rejected" && note == "" && asAgent {
		return nil, invalid("say why the finding is wrong or not worth fixing (a note)")
	}
	evidence := strings.TrimSpace(in.Evidence)
	if err := checkEvidence(evidence); err != nil {
		return nil, err
	}
	// Evidence is what shows a finding wrong: kept with a rejection only, so
	// it isn't dropped without a word from another verdict.
	if evidence != "" && state != "rejected" {
		return nil, invalid("evidence goes with a rejection (what shows the finding wrong), not with %s", state)
	}
	type ref = findingRef
	var refs []ref
	audits := map[int64]*CodeAudit{}
	for _, raw := range in.IDs {
		as, ns, ok := strings.Cut(strings.TrimPrefix(strings.TrimSpace(raw), "#"), ".")
		aid, err1 := strconv.ParseInt(as, 10, 64)
		n, err2 := strconv.Atoi(ns)
		if !ok || err1 != nil || err2 != nil || aid <= 0 || n <= 0 {
			return nil, invalid("%q isn't a finding: write AUDIT.N, like 12.3", raw)
		}
		if audits[aid] == nil {
			a, err := s.auditToMark(ctx, actor, aid)
			if err != nil {
				return nil, err
			}
			audits[aid] = a
		}
		refs = append(refs, ref{aid, n})
	}
	var issueID any
	if strings.TrimSpace(in.Issue) != "" {
		id, err := s.resolveIssueID(ctx, s.db.R, in.Issue)
		if err != nil {
			return nil, err
		}
		issueID = id
		var void bool
		if err := s.db.R.QueryRowContext(ctx, `SELECT `+filingVoidOfArg, id, id).Scan(&void); err != nil {
			return nil, err
		}
		if void && state == "confirmed" {
			return nil, invalid("%s is canceled and isn't a duplicate of an open issue, so filing into it would drop the finding: fix it, reject it with why (-m), or file it in an open issue", strings.TrimSpace(in.Issue))
		}
	}
	var by any
	if actor.User != nil && actor.User.ID != 0 && !asAgent {
		by = actor.User.ID
	}
	decidedAgent := actor.AgentName()
	if decidedAgent == "" && asAgent {
		decidedAgent = actor.CreditAgent()
	}
	var verified map[ref]verifiedRejection
	var unavailable map[ref]unavailableRejection
	if state == "rejected" && asAgent {
		var verr error
		var refused int
		verified, unavailable, refused, verr = s.prepareAgentRejections(ctx, actor, refs, note, evidence)
		if verr != nil {
			if unknown := (*modelUnknownRefusal)(nil); errors.As(verr, &unknown) {
				s.log.InfoContext(ctx, "rejection refused: session's model unknown", "session", actor.Session, "agent", actor.Agent, "findings", refused)
			}
			return nil, verr
		}
	}
	var refusedFindings int
	err := s.write(ctx, actor, func(t *tx) error {
		// Expand linked multi-model council findings bidirectionally BEFORE
		// weighRejections and refuseMarkAfterCheck so the strongest finder in a
		// consensus group governs rejection, post-check locks cannot be bypassed
		// through siblings (M1), and OpenLLMs /feedback receives exact verdicts
		// for every family the gateway served (a Cursor fallback has no gateway
		// task to report on) (WP-2067, WP-ADR167).
		allRefs, propagated, err := expandLinkedFindings(ctx, t, refs)
		if err != nil {
			return err
		}

		var records map[ref]rejectionRecord
		if state == "rejected" && asAgent {
			var err error
			if records, err = weighRejections(ctx, t, actor, evidence, allRefs, verified, unavailable); err != nil {
				refusedFindings = len(allRefs)
				return err
			}
		}
		if state == "fixed" && asAgent {
			if err := s.weighFixes(ctx, t, actor, allRefs); err != nil {
				return err
			}
		}
		touchedAudits := make(map[int64]bool, len(audits))
		for id := range audits {
			touchedAudits[id] = true
		}
		for _, r := range allRefs {
			if asAgent {
				if err := s.refuseMarkAfterCheck(ctx, t, r.audit, r.n, state, issueID != nil); err != nil {
					return err
				}
			}
			res, err := t.ExecContext(ctx, `UPDATE code_audit_findings SET state = ?, note = CASE WHEN ? = '' THEN note ELSE ? END, issue_id = CASE WHEN ? IS NOT NULL THEN ? WHEN ? = 'confirmed' THEN NULL ELSE issue_id END,
				decided_by = ?, decided_agent = ?, decided_at = CASE WHEN state = 'fixed' AND ? = 'fixed' AND decided_at IS NOT NULL THEN decided_at ELSE ? END, evidence = ?, decided_model = ?, decided_effort = ?, decided_strength = ? WHERE audit_id = ? AND ordinal = ?`,
				state, note, note, issueID, issueID, state, by, decidedAgent, state, s.nowMS(), evidence, records[r].model, records[r].effort, records[r].strength, r.audit, r.n)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 && !propagated[r] {
				return notFound(fmt.Sprintf("finding %d.%d", r.audit, r.n))
			}
			touchedAudits[r.audit] = true
			if !propagated[r] {
				if err := s.settleLeftoverFindings(ctx, t, actor, r.audit, r.n, state, note); err != nil {
					return err
				}
			}
		}
		for id := range touchedAudits {
			if s.pipelines != nil {
				if err := s.syncAuditCheckRunMarks(ctx, t, id); err != nil {
					return err
				}
			}
			var projID int64
			var status string
			if a, ok := audits[id]; ok {
				projID, status = a.projectID, a.Status
			} else {
				if err := t.QueryRowContext(ctx, `SELECT project_id, status FROM code_audits WHERE id = ?`, id).Scan(&projID, &status); err != nil {
					return err
				}
			}
			t.emit(&Event{Kind: EvCodeAudit, ProjectID: projID, Field: "findings", Old: status, New: status, Data: map[string]any{"audit": id}})
		}
		return nil
	})
	if err != nil {
		if unknown := (*modelUnknownRefusal)(nil); errors.As(err, &unknown) {
			s.log.InfoContext(ctx, "rejection refused: session's model unknown", "session", actor.Session, "agent", actor.Agent, "findings", refusedFindings)
		}
		return nil, err
	}
	var out []CodeAuditFinding
	for id := range audits {
		a, err := s.GetAudit(ctx, actor, id)
		if err != nil {
			return nil, err
		}
		for _, f := range a.Findings {
			if slices.Contains(refs, ref{id, f.Ordinal}) {
				out = append(out, f)
			}
		}
	}
	slices.SortFunc(out, func(x, y CodeAuditFinding) int { return strings.Compare(x.ID, y.ID) })
	return out, nil
}

// syncAuditCheckRunMarks recomputes author-settled fixed/rejected counts per
// panel check for auditID inside the caller's write transaction so
// quality_check_runs efficacy stays accurate immediately (WP-2077, audit H13,
// 2383.8, 2382.6). Matches againHelperStats: filed findings (findingFiledSQL)
// are tracked separately from Fixed, while fixed and unfiled confirmed findings
// count as Fixed (held).
func (s *Service) syncAuditCheckRunMarks(ctx context.Context, t *tx, auditID int64) error {
	// #nosec G202 -- findingFiledSQL is a package constant; only auditID is bound.
	rows, err := t.QueryContext(ctx, `SELECT f.state, coalesce(f.lead, ''), `+findingFiledSQL+` FROM code_audit_findings f WHERE f.audit_id = ? AND f.lead != ''`, auditID)
	if err != nil {
		return err
	}
	byCheck := map[string]pipeline.AuditCheckMarkCounts{}
	for rows.Next() {
		var st, lead string
		var filed bool
		if err := rows.Scan(&st, &lead, &filed); err != nil {
			_ = rows.Close()
			return err
		}
		for _, chk := range PanelChecksOf(lead) {
			c := byCheck[chk]
			switch {
			case filed:
				// Filed for later (confirmed + valid non-void issue on medium/low):
				// excluded from Fixed/Rejected to match againHelperStats.
			case st == "fixed" || st == "confirmed":
				c.Fixed++
			case st == "rejected":
				c.Rejected++
			}
			byCheck[chk] = c
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	if err := s.pipelines.SyncAuditMarksTx(ctx, t, auditID, byCheck); err != nil {
		return err
	}
	// Also sync multi-model council efficacy rows using only this audit's own
	// findings (origin_audit_id IS NULL OR origin_audit_id = auditID) so every
	// family—gateway or local CLI—tracks accurate settled precision (WP-2067).
	// #nosec G202 -- findingFiledSQL is a package constant; only auditID is bound.
	var mmFixed, mmRejected int
	if err := t.QueryRowContext(ctx, `SELECT
		coalesce(sum(CASE WHEN (f.state = 'fixed' OR (f.state = 'confirmed' AND NOT `+findingFiledSQL+`)) THEN 1 ELSE 0 END), 0),
		coalesce(sum(CASE WHEN f.state = 'rejected' THEN 1 ELSE 0 END), 0)
		FROM code_audit_findings f
		WHERE f.audit_id = ? AND (f.origin_audit_id IS NULL OR f.origin_audit_id = ?)`, auditID, auditID).Scan(&mmFixed, &mmRejected); err != nil {
		return err
	}
	return s.pipelines.SyncAuditMultiModelMarksTx(ctx, t, auditID, mmFixed, mmRejected)
}

// refuseMarkAfterCheck: once the check of a review round's marks has been
// asked, the marks it read are what it checked. An agent may still mark a
// finding of that round fixed (it did the work after all), confirm one that
// is open (it stays to do), or hand a medium or low one off to a follow-up
// issue (confirmed --issue KEY), but not move one into rejected or open: the
// loop would then see a round of rejections whose check passed (WP-1320).
// An audit carried onto its pull request is not held to this: babysitting and
// weighRejections govern verdicts there. The round's state can't say that, as
// a round is done once its report is in, before its marks are checked. What
// the check disputes is the check's own finding, which is not held to this
// either.
func (s *Service) refuseMarkAfterCheck(ctx context.Context, t *tx, audit int64, n int, state string, hasIssue bool) error {
	var key, was, sev string
	var carried bool
	err := t.QueryRowContext(ctx, `SELECT a.request_key, a.purpose = '' AND a.pr_id IS NOT NULL, f.state, f.severity FROM code_audit_findings f JOIN code_audits a ON a.id = f.audit_id WHERE f.audit_id = ? AND f.ordinal = ?`, audit, n).Scan(&key, &carried, &was, &sev)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	rest, ok := strings.CutPrefix(key, "review-round:")
	num, kind, _ := strings.Cut(rest, ":")
	round, err := strconv.ParseInt(num, 10, 64)
	if !ok || err != nil || (kind != "" && kind != "own" && kind != "sonnet" && kind != "other" && !isFamilyAuditKey(key)) || carried {
		return nil
	}
	if isFamilyAuditKey(key) {
		// Once the round's canonical audit (or any linked canonical audit) has
		// been carried onto the PR, marks on the carried canonical finding expand
		// to its linked siblings and must not be blocked by the sibling's review
		// key (Audit #2493.3).
		var canonCarried int
		if cerr := t.QueryRowContext(ctx, `SELECT count(*) FROM code_audits ca
			WHERE ca.purpose = '' AND ca.pr_id IS NOT NULL
			AND (ca.id = (SELECT w.audit_id FROM work_log w WHERE w.id = ? AND w.kind = 'review')
				OR EXISTS (SELECT 1 FROM code_audit_finding_links l WHERE l.sibling_audit_id = ? AND l.canonical_audit_id = ca.id))`,
			round, audit).Scan(&canonCarried); cerr != nil {
			return cerr
		}
		if canonCarried > 0 {
			return nil
		}
	}
	if state == was || state == "fixed" || (was == "open" && state == "confirmed") {
		return nil
	}
	if state == "confirmed" && hasIssue && sev != "critical" && sev != "high" {
		return nil
	}
	check, err := s.latestRoundCheckID(ctx, t, round)
	if err != nil {
		return err
	}
	if check == 0 {
		return nil
	}
	return invalid("finding %d.%d is part of a review round whose marks were checked as they stood (audit #%d): it can only be marked fixed (or, a medium or low one, confirmed --issue KEY) now. What the check disputes is the check's own finding to mark", audit, n, check)
}

// readRange takes what the runner read from a job's result: the commits the
// change ran from and to, and how many commits that is.
func (a *CodeAudit) readRange(result map[string]any) {
	if v := anyString(result["base"]); v != "" {
		a.ToSHA = excerpt(v, 64)
	}
	if v := anyString(result["diff_from"]); v != "" {
		a.FromSHA = excerpt(v, 64)
	}
	if n, ok := result["change_commits"].(float64); ok && n >= 0 {
		c := int(n)
		a.CommitCount = &c
	}
	a.FollowUpOf = excerpt(anyString(result["diff_over"]), 64)
}

// readWarmLease reads the runner's retained warm session lease (warm_session,
// warm_until unix ms) from a finished audit job's result (WP-2571, WP-2573).
func (a *CodeAudit) readWarmLease(result map[string]any) {
	ws := strings.TrimSpace(anyString(result["warm_session"]))
	if ws == "" || !warmSessionRE.MatchString(ws) {
		return
	}
	var until int64
	switch v := result["warm_until"].(type) {
	case float64:
		until = int64(v)
	case int64:
		until = v
	case int:
		until = int64(v)
	case json.Number:
		until, _ = v.Int64()
	}
	if until <= 0 {
		return
	}
	a.WarmSession = ws
	a.WarmUntil = until
}

// quietWhenClean: an audit Waypoint asked for itself (a footprint check, the
// "audit pull requests" setting's) that found nothing posts no comment
// (WP-867). Agents babysitting the pull request would only read and answer
// it; the audit's page, the pull request's footprint record and the merge's
// readiness already say it ran and cleared. A person's or an automation's
// audit still posts what they asked for.
func (a *CodeAudit) quietWhenClean() bool {
	return a.Via == "system" && len(a.Findings) == 0
}

// readNothing: the runner found nothing to read and ran no model.
func (a *CodeAudit) readNothing() bool {
	return len(a.Attempts) > 0 && a.Attempts[len(a.Attempts)-1].Outcome == "nothing"
}

// auditCLISpentCooldown bounds how long a non-gateway CLI model that failed
// with a usage limit ("spent", e.g. Cursor ActionRequiredError: out of usage)
// is skipped when another CLI follows in the chain, matching gatewayRefusedFor.
const auditCLISpentCooldown = time.Hour

// planUsageSpentWords are unambiguous plan-usage exhaustion phrases checked
// only against j.Error (never j.Tail) before starting an hour-long cooldown,
// so incidental words like "disk quota exceeded" or "billing" in job output
// cannot suppress a CLI model across audits.
var planUsageSpentWords = []string{"out of usage", "usage limit", "spend limit", "hit your limit", "included usage",
	"credit balance", "upgrade your plan", "resource_exhausted"}

func planUsageSpentError(j *stepJob) bool {
	text := strings.ToLower(j.Error)
	if text == "" || strings.Contains(text, "disk quota") {
		return false
	}
	return slices.ContainsFunc(planUsageSpentWords, func(w string) bool { return strings.Contains(text, w) }) ||
		usagePhrase.MatchString(text)
}

// slotModelRunnable reports whether model x in a's chain can run right now:
// not refused by gatewaySkip, not unreadable-exhausted, not spent, not
// quota-held, and backed by an online runner.
func (s *Service) slotModelRunnable(ctx context.Context, a *CodeAudit, repo *stepRepo, x AgentModel, now time.Time) bool {
	if x.CLI == GatewayCLI {
		if _, why := s.gatewaySkip(ctx, a, x); why != "" {
			return false
		}
	} else {
		if totalUnreadableTries(a, auditModelName(x)) > auditUnreadableRetries {
			return false
		}
		if s.auditModelSpent(ctx, a.ownerID, x, now) {
			return false
		}
		if pool := auditQuotaPool(x); pool != "" {
			if hold, qerr := s.poolQuotaHoldFor(ctx, s.db.R, a.ownerID, a.projectID, pool); qerr == nil && hold != nil {
				return false
			}
		}
	}
	raw, _ := json.Marshal(auditJobForSlot(a, repo, x))
	return s.hasOnlineRunner(ctx, a.ownerID, JobAudit, raw)
}

// hasRunnableOtherSlot reports whether a.chain after a.Slot has a model on a
// different exhaustion pool (e.g. gateway, claude, cursor, antigravity:gemini
// after antigravity:3p) that can run now: not refused by gatewaySkip, not
// itself spent, and backed by an online runner (WP-2514, WP-2570, WP-ADR178).
func (s *Service) hasRunnableOtherSlot(ctx context.Context, a *CodeAudit, repo *stepRepo, cur AgentModel, now time.Time) bool {
	curPool := auditSpentPoolKey(cur.CLI, cur.Model)
	for _, x := range a.chain[a.Slot+1:] {
		if x.CLI != GatewayCLI && auditSpentPoolKey(x.CLI, x.Model) == curPool {
			continue
		}
		if s.slotModelRunnable(ctx, a, repo, x, now) {
			return true
		}
	}
	return false
}

// auditSpentPoolKey maps (cli, model) to its shared exhaustion pool key for
// auditSpentTracker (WP-2570, WP-ADR178). Shared CLI subscription pools
// (claude, cursor, antigravity:3p, antigravity:gemini) cool down as a unit
// when any model in the pool hits a usage limit; other CLIs (e.g. opencode,
// which proxies unrelated upstream providers) stay scoped to cli/model.
func auditSpentPoolKey(cli, model string) string {
	c := strings.ToLower(strings.TrimSpace(cli))
	m := strings.ToLower(strings.TrimSpace(model))
	switch c {
	case claudeCLI:
		return QuotaPoolClaude
	case "cursor":
		return "cursor"
	case assessorCLI:
		return quotaPoolForCLI(assessorCLI, m)
	case "opencode":
		if modelselect.DefaultPool(c, "", m) == modelselect.PoolOpenCodeGo {
			return modelselect.PoolOpenCodeGo
		}
		return c + "/" + m
	default:
		return c + "/" + m
	}
}

// openLLMsAuditRouting returns the OpenLLMs capability-bar and family-exclusion
// routing fields for audit a. Shared between native opencode/openllms/* audit
// slots (auditJobForSlot) and claim-time escalation to opencode/openllms/*
// (applyEscalation) so escalated audits never lose their capability bar or
// family excludes (WP-2538, WP-2723).
func openLLMsAuditRouting(a *CodeAudit) (weakest, paid string, exclude, families, excludeFamilies []string) {
	if a.Weakest != "" {
		weakest = currentAuditBar(a.Weakest)
		paid = "fallback"
	}
	if a.Purpose == AuditCheck || a.Purpose == AuditFootprint {
		paid = "never"
	} else if a.gatewayPaid != "" {
		paid = a.gatewayPaid
	}
	if a.targetFamily != "" {
		families = []string{a.targetFamily}
		for _, g := range gatewayExcludeExceptFamily(a.targetFamily) {
			if !slices.Contains(exclude, g) && len(exclude) < 32 {
				exclude = append(exclude, g)
			}
		}
	} else {
		if ex := authorFamilyExclude(a); len(ex) > 0 {
			exclude = slices.Clone(ex)
			if fam := modelFamilyOf(a.authorModel); fam != "" {
				excludeFamilies = append(excludeFamilies, fam)
			}
		}
		for _, fam := range a.excludeFamilies {
			if fam != "" && !slices.Contains(excludeFamilies, fam) {
				excludeFamilies = append(excludeFamilies, fam)
			}
		}
		for _, g := range gatewayExcludeForFamilies(a.excludeFamilies) {
			if !slices.Contains(exclude, g) && len(exclude) < 32 {
				exclude = append(exclude, g)
			}
		}
	}
	return weakest, paid, exclude, families, excludeFamilies
}

// auditJobForSlot builds the AgentJob for audit slot m, including OpenLLMs
// capability-bar and family-exclusion fields on opencode/openllms/* slots so
// both advanceAuditNow and hasRunnableOtherCLI validate the exact same
// runner feature requirements (FeatureOpenLLMs, WP-2538).
func auditJobForSlot(a *CodeAudit, repo *stepRepo, m AgentModel) AgentJob {
	in := auditJob(a, repo, m)
	if m.CLI == "opencode" && opencode.IsOpenLLMs(m.Model) {
		in.GatewayWeakest, in.GatewayPaid, in.GatewayExclude, in.GatewayFamilies, in.GatewayExcludeFamilies = openLLMsAuditRouting(a)
	}
	return in
}

type auditSpentPoolMapKey struct {
	ownerID int64
	pool    string
}

type auditSpentEntry struct {
	until time.Time
	at    time.Time
	cli   string
}

type auditSpentTracker struct {
	mu      sync.Mutex
	until   map[auditSpentPoolMapKey]auditSpentEntry
	cleared map[auditSpentPoolMapKey]time.Time
}

// helperRunsHitPlanLimit reports whether any Claude helper run recorded a plan
// usage limit (skipped, failed, or partial error text, or a second-read cut
// reason), excluding transient rate-limit messages (WP-2514).
func helperRunsHitPlanLimit(runs []AuditHelperRun) bool {
	isPlanLimit := func(s string) bool {
		return PlanLimitText(s) && !strings.Contains(strings.ToLower(s), "rate limit")
	}
	for _, hr := range runs {
		if (hr.State == "skipped" || hr.State == "failed" || hr.State == "partial") && isPlanLimit(hr.Error) {
			return true
		}
		for _, c := range hr.Cut {
			if isPlanLimit(c.Why) {
				return true
			}
		}
	}
	return false
}

func (t *auditSpentTracker) note(now time.Time, ownerID int64, cli, model string) {
	t.noteUntil(now, now.Add(auditCLISpentCooldown), ownerID, cli, model)
}

func (t *auditSpentTracker) noteUntil(now, until time.Time, ownerID int64, cli, model string) {
	if !until.After(now) {
		until = now.Add(auditCLISpentCooldown)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.until == nil {
		t.until = map[auditSpentPoolMapKey]auditSpentEntry{}
	}
	for k, e := range t.until {
		if !now.Before(e.until) {
			delete(t.until, k)
		}
	}
	k := auditSpentPoolMapKey{ownerID: ownerID, pool: auditSpentPoolKey(cli, model)}
	delete(t.cleared, k)
	if prev, ok := t.until[k]; !ok || until.After(prev.until) {
		t.until[k] = auditSpentEntry{until: until, at: now, cli: strings.ToLower(strings.TrimSpace(cli))}
	}
}

// poolUntil is when the owner's cooldown on a quota pool (by its key, as
// auditSpentPoolKey names it) ends, or the zero time when none is running.
func (t *auditSpentTracker) poolUntil(now time.Time, ownerID int64, pool string) time.Time {
	u, _, _ := t.activeEntryPool(now, ownerID, pool)
	return u
}

func (t *auditSpentTracker) activeEntryPool(now time.Time, ownerID int64, pool string) (until, at time.Time, ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	k := auditSpentPoolMapKey{ownerID: ownerID, pool: pool}
	e, ok := t.until[k]
	if !ok {
		return time.Time{}, time.Time{}, false
	}
	if !now.Before(e.until) {
		delete(t.until, k)
		return time.Time{}, time.Time{}, false
	}
	return e.until, e.at, true
}

func (t *auditSpentTracker) clearPoolIfMatch(ownerID int64, pool string, until, at time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	k := auditSpentPoolMapKey{ownerID: ownerID, pool: pool}
	e, ok := t.until[k]
	if !ok {
		return true
	}
	if e.until.Equal(until) && e.at.Equal(at) {
		delete(t.until, k)
		return true
	}
	return false
}

func (t *auditSpentTracker) clear(ownerID int64, cli, model string) {
	t.clearAt(time.Time{}, ownerID, cli, model)
}

func (t *auditSpentTracker) clearAt(now time.Time, ownerID int64, cli, model string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	k := auditSpentPoolMapKey{ownerID: ownerID, pool: auditSpentPoolKey(cli, model)}
	delete(t.until, k)
	if !now.IsZero() {
		if t.cleared == nil {
			t.cleared = map[auditSpentPoolMapKey]time.Time{}
		}
		t.cleared[k] = now
	}
}

func (t *auditSpentTracker) startedBeforeNote(now time.Time, ownerID int64, cli, model string, startedAt time.Time) bool {
	if startedAt.IsZero() {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	k := auditSpentPoolMapKey{ownerID: ownerID, pool: auditSpentPoolKey(cli, model)}
	e, ok := t.until[k]
	if !ok || !now.Before(e.until) {
		return false
	}
	return startedAt.Before(e.at)
}

func (t *auditSpentTracker) clearedAtCLI(ownerID int64, cli string) time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.cleared[auditSpentPoolMapKey{ownerID: ownerID, pool: auditSpentPoolKey(cli, "")}]
}

func (t *auditSpentTracker) clearCLI(ownerID int64, cli string) {
	c := strings.ToLower(strings.TrimSpace(cli))
	t.mu.Lock()
	defer t.mu.Unlock()
	for k, e := range t.until {
		if k.ownerID == ownerID && e.cli == c {
			delete(t.until, k)
		}
	}
}

func (t *auditSpentTracker) active(now time.Time, ownerID int64, cli, model string) bool {
	return !t.untilModel(now, ownerID, cli, model).IsZero()
}

func (t *auditSpentTracker) activeEntry(now time.Time, ownerID int64, cli, model string) (until, at time.Time, ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	k := auditSpentPoolMapKey{ownerID: ownerID, pool: auditSpentPoolKey(cli, model)}
	e, ok := t.until[k]
	if !ok {
		return time.Time{}, time.Time{}, false
	}
	if !now.Before(e.until) {
		delete(t.until, k)
		return time.Time{}, time.Time{}, false
	}
	return e.until, e.at, true
}

func (t *auditSpentTracker) untilModel(now time.Time, ownerID int64, cli, model string) time.Time {
	u, _, _ := t.activeEntry(now, ownerID, cli, model)
	return u
}

func (t *auditSpentTracker) untilCLI(now time.Time, ownerID int64, cli string) time.Time {
	u, _, _ := t.activeEntryCLI(now, ownerID, cli)
	return u
}

func (t *auditSpentTracker) activeEntryCLI(now time.Time, ownerID int64, cli string) (until, at time.Time, ok bool) {
	c := strings.ToLower(strings.TrimSpace(cli))
	t.mu.Lock()
	defer t.mu.Unlock()
	for k, e := range t.until {
		if !now.Before(e.until) {
			delete(t.until, k)
			continue
		}
		if k.ownerID == ownerID && e.cli == c {
			if !ok || e.until.Before(until) {
				until, at, ok = e.until, e.at, true
			}
		}
	}
	return until, at, ok
}

func jsonList(list []string) string {
	if len(list) == 0 {
		return "[]"
	}
	b, _ := json.Marshal(list)
	return string(b)
}

func listJSON(v string) []string {
	out := []string{}
	_ = json.Unmarshal([]byte(v), &out)
	if out == nil {
		out = []string{}
	}
	return out
}
