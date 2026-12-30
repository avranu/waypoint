// Package fleetrecovery implements Layer 2's pure, outcome-based fleet stall
// detector and bounded recovery planner (WP-2999, WP-ADR151).
//
// It intentionally imports ONLY the Go standard library — zero Layer 1
// routing, fallback, modelselect, gateway, or LLM dependencies — so Layer 2
// remains strictly independent and recovers stalls even when Layer 1 prevention
// is bypassed or broken.
package fleetrecovery

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

const (
	// Stall kinds recorded in fleet_recovery_actions.
	KindStuckAudit        = "stuck_audit"
	KindStrandedDeferred  = "stranded_deferred"
	KindUnarmedDraft      = "unarmed_draft"
	KindRestingBabysit    = "resting_babysit"
	KindObsoleteCandidate = "obsolete_candidate"

	// Target types recorded in fleet_recovery_actions.
	TargetAudit   = "code_audit"
	TargetIssue   = "issue"
	TargetPR      = "pull_request"
	TargetBabysit = "babysit"

	// Bounded recovery action verbs.
	ActionRerouteAudit           = "reroute_audit"
	ActionReconcileDeferredPR    = "reconcile_deferred_pr"
	ActionDispatchDeferredResume = "dispatch_deferred_resume"
	ActionWakeUnarmedDraft       = "wake_unarmed_draft"
	ActionAutoArmGreenDraft      = "auto_arm_green_draft"
	ActionOverrideBabysitPool    = "override_babysit_pool"
	ActionPlumbingMergeBase      = "plumbing_merge_base"

	DefaultMaxAttempts = 2
	DefaultBackoffBase = 5 * time.Minute
	// DefaultOverrideTTL bounds an in-memory Layer 2 babysit pool override to
	// ~1-2 babysit rounds (15m) so it self-heals after expiry or restart (Audit 7296.12).
	DefaultOverrideTTL = 15 * time.Minute
)

// Config holds thresholds and caps for Layer 2 stall detection and recovery.
type Config struct {
	AuditStuckAfter        time.Duration
	UnarmedDraftStuckAfter time.Duration
	GreenDraftStuckAfter   time.Duration
	RestingBabysitAfter    time.Duration
	ObsoleteCandidateAfter time.Duration
	MaxAttempts            int
	BackoffBase            time.Duration
	OverrideTTL            time.Duration
}

// DefaultConfig returns production defaults for Layer 2 fleet recovery,
// calibrated against the 2026-12-29 fleet stall incident (10m clears ordinary
// runner/CI jitter while intervening orders of magnitude faster than the 11-14h
// audit and 38h candidate stalls; 15m/30m gives owning sessions ample grace to
// finish or arm before recovery intervenes; 2 attempts + 5m/15m backoff caps
// blast radius before a single escalation; WP-2999).
func DefaultConfig() Config {
	return Config{
		AuditStuckAfter:        10 * time.Minute,
		UnarmedDraftStuckAfter: 15 * time.Minute,
		GreenDraftStuckAfter:   30 * time.Minute,
		RestingBabysitAfter:    10 * time.Minute,
		ObsoleteCandidateAfter: 10 * time.Minute,
		MaxAttempts:            DefaultMaxAttempts,
		BackoffBase:            DefaultBackoffBase,
		OverrideTTL:            DefaultOverrideTTL,
	}
}

// PoolScope scopes ground-truth pool health to a specific (owner, project) pair
// so stricter project-level quota ceilings and pace limits are respected.
type PoolScope struct {
	OwnerID   int64
	ProjectID int64
}

// PoolHealth describes one candidate execution pool for an owner, derived
// directly from ground-truth runner heartbeats and quota readings.
type PoolHealth struct {
	Pool         string
	CLI          string
	Model        string
	Family       string
	Healthy      bool
	PauseGuarded bool
	RunnerOnline bool
	SupportsJob  map[string]bool // "audit", "agent"
}

// AuditItem is a queued audit row observed in ground-truth SQLite state.
type AuditItem struct {
	AuditID         int64
	JobID           int64
	OwnerID         int64
	ProjectID       int64
	Repo            string
	BlockedPool     string
	AuthorFamily    string
	TargetFamily    string
	ExplicitModels  bool
	SiblingFamilies []string
	QueuedSince     time.Time
	HumanBlocked    bool
	ChainModels     []string
}

// DeferredItem is an open To Do "Resume review and ship" task past its reset.
type DeferredItem struct {
	IssueID          int64
	ProjectID        int64
	OwnerID          int64
	IssueKey         string
	OriginalIssueKey string
	Repo             string
	Branch           string
	HeadSHA          string
	ResetAt          time.Time
	HasOpenPR        bool
	OpenPRID         int64
	OpenPRState      string
	HumanBlocked     bool
}

// UnarmedDraftItem is an unarmed draft PR with a dead/ended owning session.
type UnarmedDraftItem struct {
	PRID         int64
	OwnerID      int64
	ProjectID    int64
	Repo         string
	Number       int
	HeadSHA      string
	WipAuto      bool
	ArmDeclined  bool
	SessionEnded bool
	HasBabysit   bool
	HasFindings  bool
	HasFailedCI  bool
	GreenClean   bool
	StalledSince time.Time
	HumanBlocked bool
}

// RestingBabysitItem is an active babysitter parked on a quota/backoff wait.
type RestingBabysitItem struct {
	BabysitID      int64
	PRID           int64
	OwnerID        int64
	ProjectID      int64
	Repo           string
	Number         int
	HeadSHA        string
	Wait           string
	BlockedPool    string
	BackedOffPools []string
	RestingSince   time.Time
	HumanBlocked   bool
}

// ObsoleteCandidateItem is an armed PR blocked solely by a synthetic
// merge-queue candidate failure whose base_sha is behind current base tip.
type ObsoleteCandidateItem struct {
	PRID               int64
	ProjectID          int64
	Repo               string
	Number             int
	HeadSHA            string
	BaseRef            string
	CandidateBaseSHA   string
	CurrentBaseTip     string
	BlockingDownstream int
	StalledSince       time.Time
	HumanBlocked       bool
}

// Snapshot is the complete ground-truth input evaluated by Plan.
type Snapshot struct {
	Pools              map[int64][]PoolHealth
	ProjectPools       map[PoolScope][]PoolHealth
	StuckAudits        []AuditItem
	StrandedDeferred   []DeferredItem
	UnarmedDrafts      []UnarmedDraftItem
	RestingBabysits    []RestingBabysitItem
	ObsoleteCandidates []ObsoleteCandidateItem
}

func (s Snapshot) poolsFor(ownerID, projectID int64) []PoolHealth {
	if projectID != 0 && len(s.ProjectPools) > 0 {
		if p, ok := s.ProjectPools[PoolScope{OwnerID: ownerID, ProjectID: projectID}]; ok {
			return p
		}
	}
	return s.Pools[ownerID]
}

// LedgerKey uniquely identifies one stall fingerprint for bounded retries.
type LedgerKey struct {
	Kind        string
	TargetType  string
	TargetID    int64
	Fingerprint string
}

// LedgerEntry records prior automated attempts and escalation state.
type LedgerEntry struct {
	Attempts      int
	LastAttemptAt time.Time
	NextAttemptAt time.Time
	EscalatedAt   time.Time
}

// PlanAction is one deterministic, bounded recovery (or escalation) step.
type PlanAction struct {
	Kind             string
	TargetType       string
	TargetID         int64
	ProjectID        int64
	OwnerID          int64
	Fingerprint      string
	Action           string
	TargetCLI        string
	TargetModel      string
	OpenPRID         int64
	IssueKey         string
	OriginalIssueKey string
	Repo             string
	Branch           string
	HeadSHA          string
	Reason           string
	Escalate         bool
}

// BackoffDuration returns the bounded exponential backoff after attempt n (1-based).
func BackoffDuration(base time.Duration, attempt int) time.Duration {
	if base <= 0 {
		base = DefaultBackoffBase
	}
	if attempt <= 1 {
		return base
	}
	// Attempt 1 -> 1x (5m), Attempt 2 -> 3x (15m), capped at 1h.
	d := base * time.Duration(1<<min(attempt-1, 4))
	if attempt == 2 {
		d = base * 3
	}
	if d > time.Hour {
		d = time.Hour
	}
	return d
}

// Plan inspects ground-truth fleet state and emits bounded, idempotent
// recovery actions (or single deduplicated escalations once retries exhaust).
func Plan(now time.Time, cfg Config, snap Snapshot, ledger map[LedgerKey]LedgerEntry) []PlanAction {
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = DefaultMaxAttempts
	}
	if cfg.BackoffBase <= 0 {
		cfg.BackoffBase = DefaultBackoffBase
	}
	var out []PlanAction
	gate := func(act PlanAction) {
		key := LedgerKey{
			Kind:        act.Kind,
			TargetType:  act.TargetType,
			TargetID:    act.TargetID,
			Fingerprint: act.Fingerprint,
		}
		entry := ledger[key]
		if !entry.EscalatedAt.IsZero() {
			return
		}
		if entry.Attempts >= cfg.MaxAttempts {
			act.Escalate = true
			out = append(out, act)
			return
		}
		if !entry.NextAttemptAt.IsZero() && now.Before(entry.NextAttemptAt) {
			return
		}
		out = append(out, act)
	}

	// Detector A: Queued audits stuck past threshold on a genuinely unhealthy
	// or offline tracked quota pool with a healthy cross-family alternate pool
	// available. Healthy queued audits and non-quota-pool audits (e.g. gateway)
	// waiting in normal backlog are left alone.
	for _, a := range snap.StuckAudits {
		if a.HumanBlocked || a.ExplicitModels || a.QueuedSince.IsZero() || now.Sub(a.QueuedSince) < cfg.AuditStuckAfter {
			continue
		}
		pools := snap.poolsFor(a.OwnerID, a.ProjectID)
		if !poolUnhealthy(pools, a.BlockedPool) || poolPauseGuarded(pools, a.BlockedPool) {
			continue
		}
		var excludeFams []string
		if a.TargetFamily == "" && a.AuthorFamily != "" {
			excludeFams = append(excludeFams, a.AuthorFamily)
		}
		excludeFams = append(excludeFams, a.SiblingFamilies...)
		alt := pickHealthyAlternate(pools, a.BlockedPool, a.TargetFamily, excludeFams, nil, "audit", a.ChainModels)
		if alt == nil {
			continue
		}
		gate(PlanAction{
			Kind:        KindStuckAudit,
			TargetType:  TargetAudit,
			TargetID:    a.AuditID,
			ProjectID:   a.ProjectID,
			OwnerID:     a.OwnerID,
			Fingerprint: fmt.Sprintf("job:%d:pool:%s", a.JobID, a.BlockedPool),
			Action:      ActionRerouteAudit,
			TargetCLI:   alt.CLI,
			TargetModel: alt.Model,
			Repo:        a.Repo,
			Reason:      fmt.Sprintf("audit #%d queued >%s on blocked pool %s while %s/%s is healthy", a.AuditID, cfg.AuditStuckAfter, a.BlockedPool, alt.CLI, alt.Model),
		})
	}

	// Detector B: Stranded post-reset "Resume review and ship" tasks (even when
	// autopilot is OFF).
	for _, d := range snap.StrandedDeferred {
		if d.HumanBlocked {
			continue
		}
		if !d.ResetAt.IsZero() && now.Before(d.ResetAt) {
			continue
		}
		if d.HasOpenPR && d.OpenPRID != 0 {
			gate(PlanAction{
				Kind:             KindStrandedDeferred,
				TargetType:       TargetIssue,
				TargetID:         d.IssueID,
				ProjectID:        d.ProjectID,
				OwnerID:          d.OwnerID,
				Fingerprint:      fmt.Sprintf("pr:%d:%s", d.OpenPRID, d.OpenPRState),
				Action:           ActionReconcileDeferredPR,
				OpenPRID:         d.OpenPRID,
				IssueKey:         d.IssueKey,
				OriginalIssueKey: d.OriginalIssueKey,
				Repo:             d.Repo,
				Branch:           d.Branch,
				HeadSHA:          d.HeadSHA,
				Reason:           fmt.Sprintf("deferred task %s superseded by %s PR #%d on branch %s", d.IssueKey, d.OpenPRState, d.OpenPRID, d.Branch),
			})
			continue
		}
		pools := snap.poolsFor(d.OwnerID, d.ProjectID)
		if anyPoolPauseGuarded(pools) {
			continue
		}
		alt := pickHealthyAlternate(pools, "", "", nil, nil, "agent", nil)
		if alt == nil {
			continue
		}
		gate(PlanAction{
			Kind:             KindStrandedDeferred,
			TargetType:       TargetIssue,
			TargetID:         d.IssueID,
			ProjectID:        d.ProjectID,
			OwnerID:          d.OwnerID,
			Fingerprint:      fmt.Sprintf("reset:%d:sha:%s", d.ResetAt.Unix(), d.HeadSHA),
			Action:           ActionDispatchDeferredResume,
			TargetCLI:        alt.CLI,
			TargetModel:      alt.Model,
			IssueKey:         d.IssueKey,
			OriginalIssueKey: d.OriginalIssueKey,
			Repo:             d.Repo,
			Branch:           d.Branch,
			HeadSHA:          d.HeadSHA,
			Reason:           fmt.Sprintf("deferred task %s past reset with no owner; dispatching continuation on %s/%s", d.IssueKey, alt.CLI, alt.Model),
		})
	}

	// Detector C: Unarmed WipAuto drafts with dead owning sessions and open
	// audit findings/failed CI (or green clean idle drafts).
	for _, u := range snap.UnarmedDrafts {
		if u.HumanBlocked || !u.WipAuto || !u.SessionEnded || u.StalledSince.IsZero() {
			continue
		}
		if (u.HasFindings || u.HasFailedCI) && !u.HasBabysit && now.Sub(u.StalledSince) >= cfg.UnarmedDraftStuckAfter {
			gate(PlanAction{
				Kind:        KindUnarmedDraft,
				TargetType:  TargetPR,
				TargetID:    u.PRID,
				ProjectID:   u.ProjectID,
				OwnerID:     u.OwnerID,
				Fingerprint: fmt.Sprintf("work:sha:%s", u.HeadSHA),
				Action:      ActionWakeUnarmedDraft,
				Repo:        u.Repo,
				HeadSHA:     u.HeadSHA,
				Reason:      fmt.Sprintf("unarmed draft %s#%d has ended session with unresolved findings/CI and no babysitter", u.Repo, u.Number),
			})
			continue
		}
		if u.GreenClean && !u.ArmDeclined && now.Sub(u.StalledSince) >= cfg.GreenDraftStuckAfter {
			gate(PlanAction{
				Kind:        KindUnarmedDraft,
				TargetType:  TargetPR,
				TargetID:    u.PRID,
				ProjectID:   u.ProjectID,
				OwnerID:     u.OwnerID,
				Fingerprint: fmt.Sprintf("green:sha:%s", u.HeadSHA),
				Action:      ActionAutoArmGreenDraft,
				Repo:        u.Repo,
				HeadSHA:     u.HeadSHA,
				Reason:      fmt.Sprintf("unarmed green draft %s#%d idle past %s with clean CI and audits", u.Repo, u.Number, cfg.GreenDraftStuckAfter),
			})
		}
	}

	// Detector D: Resting babysitters parked on quota/opencode while an idle
	// healthy alternate pool is available.
	for _, rb := range snap.RestingBabysits {
		if rb.HumanBlocked || rb.RestingSince.IsZero() || now.Sub(rb.RestingSince) < cfg.RestingBabysitAfter {
			continue
		}
		pools := snap.poolsFor(rb.OwnerID, rb.ProjectID)
		if poolPauseGuarded(pools, rb.BlockedPool) {
			continue
		}
		alt := pickHealthyAlternate(pools, rb.BlockedPool, "", nil, rb.BackedOffPools, "agent", nil)
		if alt == nil {
			continue
		}
		gate(PlanAction{
			Kind:        KindRestingBabysit,
			TargetType:  TargetBabysit,
			TargetID:    rb.BabysitID,
			ProjectID:   rb.ProjectID,
			OwnerID:     rb.OwnerID,
			Fingerprint: fmt.Sprintf("sha:%s:blocked:%s:alt:%s", rb.HeadSHA, rb.BlockedPool, alt.Pool),
			Action:      ActionOverrideBabysitPool,
			TargetCLI:   alt.CLI,
			TargetModel: alt.Model,
			OpenPRID:    rb.PRID,
			Repo:        rb.Repo,
			HeadSHA:     rb.HeadSHA,
			Reason:      fmt.Sprintf("babysit on %s#%d resting on %s while %s/%s is healthy", rb.Repo, rb.Number, rb.BlockedPool, alt.CLI, alt.Model),
		})
	}

	// Detector E: Armed PRs (including merge-line chain blockers) stuck solely
	// on an obsolete merge-queue candidate push failure after base moved on.
	for _, oc := range snap.ObsoleteCandidates {
		if oc.HumanBlocked || oc.CurrentBaseTip == "" || oc.CandidateBaseSHA == "" {
			continue
		}
		if strings.EqualFold(oc.CurrentBaseTip, oc.CandidateBaseSHA) {
			continue
		}
		if !oc.StalledSince.IsZero() && now.Sub(oc.StalledSince) < cfg.ObsoleteCandidateAfter {
			continue
		}
		gate(PlanAction{
			Kind:        KindObsoleteCandidate,
			TargetType:  TargetPR,
			TargetID:    oc.PRID,
			ProjectID:   oc.ProjectID,
			Fingerprint: fmt.Sprintf("sha:%s:base:%s", oc.HeadSHA, oc.CurrentBaseTip),
			Action:      ActionPlumbingMergeBase,
			Repo:        oc.Repo,
			Branch:      oc.BaseRef,
			HeadSHA:     oc.HeadSHA,
			Reason:      fmt.Sprintf("%s#%d blocked solely by obsolete merge-queue candidate failure (base %s -> %s; blocking %d downstream PRs)", oc.Repo, oc.Number, shortSHA(oc.CandidateBaseSHA), shortSHA(oc.CurrentBaseTip), oc.BlockingDownstream),
		})
	}

	return out
}

func isTrackedQuotaPool(pool string) bool {
	switch strings.ToLower(strings.TrimSpace(pool)) {
	case "claude", "antigravity:gemini", "antigravity:3p":
		return true
	default:
		return false
	}
}

func poolUnhealthy(pools []PoolHealth, pool string) bool {
	if !isTrackedQuotaPool(pool) {
		return false
	}
	for i := range pools {
		if strings.EqualFold(pools[i].Pool, pool) {
			return !pools[i].Healthy || !pools[i].RunnerOnline
		}
	}
	// Tracked quota pool absent from online runner snapshot (runner offline/missing).
	return true
}

func poolPauseGuarded(pools []PoolHealth, pool string) bool {
	if !isTrackedQuotaPool(pool) {
		return false
	}
	for i := range pools {
		if strings.EqualFold(pools[i].Pool, pool) {
			return pools[i].PauseGuarded
		}
	}
	return false
}

func anyPoolPauseGuarded(pools []PoolHealth) bool {
	for i := range pools {
		if pools[i].PauseGuarded {
			return true
		}
	}
	return false
}

func pickHealthyAlternate(pools []PoolHealth, blockedPool, targetFamily string, excludeFamilies, excludePools []string, jobKind string, excludeModels []string) *PoolHealth {
	for i := range pools {
		p := &pools[i]
		if !p.Healthy || !p.RunnerOnline || p.PauseGuarded {
			continue
		}
		if blockedPool != "" && strings.EqualFold(p.Pool, blockedPool) {
			continue
		}
		if slices.ContainsFunc(excludePools, func(ep string) bool { return strings.EqualFold(strings.TrimSpace(ep), p.Pool) }) {
			continue
		}
		if targetFamily != "" && !strings.EqualFold(p.Family, targetFamily) {
			continue
		}
		if p.Family != "" && slices.ContainsFunc(excludeFamilies, func(ef string) bool { return ef != "" && strings.EqualFold(ef, p.Family) }) {
			continue
		}
		if jobKind != "" && len(p.SupportsJob) > 0 && !p.SupportsJob[jobKind] {
			continue
		}
		full := strings.TrimSpace(p.CLI + "/" + p.Model)
		if slices.ContainsFunc(excludeModels, func(m string) bool { return strings.EqualFold(strings.TrimSpace(m), full) }) {
			continue
		}
		return p
	}
	return nil
}

func shortSHA(s string) string {
	if len(s) > 7 {
		return s[:7]
	}
	return s
}
