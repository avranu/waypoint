package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/modelselect"
	"git.jmann.me/claude/waypoint/internal/core/quota"
	"git.jmann.me/claude/waypoint/internal/opencode"
)

// runnerWaitPrefix starts the wait message while a babysit waits for an
// eligible runner to come online or sign in (WP-501, WP-2152).
const runnerWaitPrefix = "waiting for a runner of "

// gateRetryPrefix starts the wait message while a round's runner gate can't
// be read (the forge or the database didn't answer) and is retried.
const gateRetryPrefix = "waiting to retry the runner check: "

// isRunnerWait says whether wait is a round waiting for a runner to take it:
// for one to come online or sign in, or for a gate read to succeed. Both
// hand over once they've waited babysitRunnerGrace in all.
func isRunnerWait(wait string) bool {
	return strings.HasPrefix(wait, runnerWaitPrefix) || strings.HasPrefix(wait, gateRetryPrefix)
}

func runnerHasCLI(r *Runner, cli string) bool {
	return slices.ContainsFunc(r.CLIs, func(c RunnerCLI) bool { return c.Name == cli })
}

// ownerHasClaudeRunner reports whether ownerID has at least one registered
// runner with Claude Code installed (WP-2220).
func (s *Service) ownerHasClaudeRunner(ctx context.Context, ownerID int64) (bool, error) {
	if ownerID == 0 {
		return false, nil
	}
	runners, err := s.ownerRunners(ctx, ownerID)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(runners, func(r *Runner) bool { return runnerHasCLI(r, claudeCLI) }), nil
}

// cliReady is the test for a runner that can take a round on cli.
func cliReady(cli string) func(*Runner) bool {
	return func(r *Runner) bool { return runnerCLIReady(r, cli) }
}

func runnerCLIReady(r *Runner, cli string) bool {
	return r.Online && slices.ContainsFunc(r.CLIs, func(c RunnerCLI) bool {
		return c.Name == cli && (c.SignedIn == nil || *c.SignedIn)
	})
}

// roundCLI is the CLI a round on rung r runs on: Antigravity for the
// assessor, Claude Code for every other rung.
func roundCLI(r rung) string {
	if r == rungAssessor {
		return assessorCLI
	}
	return claudeCLI
}

// claudeQuotaExhausted reports whether b's owner's Claude Code quota is known
// exhausted right now (recorded Claude usage limit on b, in-memory auditSpent
// from a recent babysit/audit/session plan limit, or >=99% quota sample whose
// reset hasn't passed). Temporary WP-2460 burst/pace holds (babysitHeld below
// 99%) are left to WP-2460's resting flow rather than triggering Antigravity
// fallback (WP-2514).
func (s *Service) claudeQuotaExhausted(ctx context.Context, b *Babysit) bool {
	return s.claudeQuotaExhaustedAt(ctx, b, s.now())
}

func (s *Service) claudeQuotaExhaustedAt(ctx context.Context, b *Babysit, now time.Time) bool {
	if s.limitWaitAt(ctx, b, claudeCLI, now) != "" {
		return true
	}
	return s.auditModelSpent(ctx, b.ownerID, AgentModel{CLI: claudeCLI}, now)
}

type roundFallback struct {
	cli          string
	model        string
	fallbackWait string
	fallbackWhy  string
	fellBack     bool
	runners      []*Runner
	hasRunners   bool
	runnersErr   error
}

// resolveRoundFallback returns the effective CLI, fallback model, and optional
// wait message for a planned round when Claude Code quota is exhausted or the
// owner only has Antigravity runners (WP-2514). When falling back to
// Antigravity:
//   - rungBase prefers Antigravity Claude Sonnet 5.5 (antigravity:3p) and falls
//     through to Antigravity Gemini 4 Neon (antigravity:gemini) if 3P is full
//     or usage-limited.
//   - rungStrong prefers Antigravity Gemini 4 Neon and falls through to
//     Antigravity Claude Sonnet 5.5 if Gemini is full or usage-limited.
//
// If Claude quota is exhausted and no Antigravity runner is ready:
//   - when the owner has a Claude runner and WP-2460 babysitHeld is active,
//     returns plannedCLI with fallbackWait="" so dispatchRound enters
//     BabysitResting with the quota hold;
//   - when the owner has a Claude runner without a WP-2460 hold, returns a
//     Claude quota/limit wait so a doomed Claude job is never enqueued;
//   - when the owner has only an Antigravity runner (currently offline),
//     returns assessorCLI with fallbackWait="" so runner-grace waits on
//     Antigravity instead of handing over for Claude.
//
// If an Antigravity runner IS ready but every eligible Antigravity pool is
// limited or full, fallbackWait holds cleanly until the earliest lift across
// eligible CLIs (never falling through to Claude). If reading the owner's
// runners fails, the round waits to retry (or holds on Claude quota when
// exhausted) instead of assuming no Antigravity runner exists.
func (s *Service) resolveRoundFallback(ctx context.Context, b *Babysit, pr *PullRequest, r rung) (cli, model, fallbackWait string, fellBack bool) {
	res := s.resolveRoundFallbackInfo(ctx, b, pr, r)
	return res.cli, res.model, res.fallbackWait, res.fellBack
}

// resolveRoundFallbackInfo decides the effective CLI, fallback model, and
// optional wait message for a planned round (WP-2514, WP-2538):
//  1. When the primary CLI is ready, not limited, and (for Claude) not
//     quota-exhausted:
//     - If Claude is held by a WP-2460 pace/burst hold AND an opencode+OpenLLMs
//     runner is online and not limited, divert to opencode/openllms/code with
//     paid="never" (free pools only; if no free model meets the bar, opencode
//     backs off and the babysit rests cleanly under WP-2460; WP-2870).
//     - Otherwise return plannedCLI untouched so normal dispatch and WP-2460
//     resting behave identically to main.
//  2. When the primary CLI cannot run (missing/offline runner, active limit, or
//     Claude quota exhaustion):
//     - Primary smart fallback: opencode + openllms/code (free-only capability-bar
//     routing, paid="never") whenever an opencode+OpenLLMs runner is online and
//     not in limit backoff.
//     - Client-side local fallback (Claude exhausted only, when OpenLLMs is not
//     ready now): Antigravity (3P Sonnet then Gemini Neon on rungBase; Gemini
//     Neon then 3P Sonnet on rungStrong), or hold until the earliest lift
//     across eligible CLIs (never falling through to exhausted Claude).
//     - Otherwise hold on the earliest active limit (ignoring unrelated opencode
//     backoffs when no OpenLLMs runner is online), or fall through to runner
//     grace / handover.
func (s *Service) resolveRoundFallbackInfo(ctx context.Context, b *Babysit, pr *PullRequest, r rung) roundFallback {
	plannedCLI := roundCLI(r)
	plannedModel := ""
	if r == rungAssessor {
		plannedModel = assessorModel
	}
	now := s.now()
	ownerName := cmp(b.Owner.DisplayName, "its owner")
	runners, err := s.ownerRunners(ctx, b.ownerID)
	// Layer 2 fleet recovery can inject a bounded pool override when a resting
	// babysit has an idle healthy alternate pool (WP-2999). Recheck current
	// pool availability (including b.limits, auditSpent, quota exhaustion, and
	// project-level quota holds) before applying the override so a pool that
	// filled or rate-limited after planning is never dispatched into (Audit
	// 7213.9, 7213.15). Leave it intact across multiple resolveRoundFallbackInfo
	// calls within dispatchRound; dispatchRound clears it once enqueued.
	if rawOv, ok := s.fleetRecoveryOverrides.Load(b.PRID); ok {
		if ov, _ := rawOv.(fleetRecoveryPoolOverride); ov.cli != "" && ov.expires.After(now) && err == nil {
			if slices.ContainsFunc(runners, cliReady(ov.cli)) {
				ovProj := b.ownerProject
				if pr != nil {
					if pid, perr := s.attachedProject(ctx, s.db.R, pr.ForgeID, pr.Repo); perr == nil && pid != 0 {
						ovProj = pid
					}
				}
				ovPool := quotaPoolForCLI(ov.cli, ov.model)
				if ovPool == "" {
					ovPool = ov.cli
				}
				if s.poolAvailabilityAt(ctx, s.db.R, b.ownerID, ovProj, ovPool, ov.cli, ov.model, b, runners, true, now).Usable() {
					return roundFallback{cli: ov.cli, model: ov.model, fallbackWhy: "fleet_recovery_override", fellBack: true, runners: runners, hasRunners: true}
				}
				s.fleetRecoveryOverrides.Delete(b.PRID)
			}
		} else {
			s.fleetRecoveryOverrides.Delete(b.PRID)
		}
	}
	claudeExhausted := plannedCLI == claudeCLI && s.claudeQuotaExhaustedAt(ctx, b, now)
	var claudeHold *claudeQuotaHold
	if plannedCLI == claudeCLI && pr != nil {
		claudeHold = s.babysitHeld(ctx, b, pr)
	}
	// Pace/ceiling holds (PauseWeek, PauseFiveHour, PauseWeekMax) cascade to
	// Tier 2 healthy alternate pools when Tier 1 free-only OpenLLMs is
	// unavailable. Live PauseGuard still permits Tier 1 free-only OpenLLMs
	// (paid="never"; WP-2870), and rests cleanly without cascading to Tier 2
	// paid/local pools when OpenLLMs is unavailable (WP-2460, WP-2973, WP-2999).
	claudePaceHeld := plannedCLI == claudeCLI && !claudeExhausted && claudeHold != nil && claudeHold.Kind != PauseGuard

	var earliest time.Time
	var earliestWait string
	var anyWait string
	consider := func(at time.Time, wait string) {
		if wait == "" {
			return
		}
		if anyWait == "" {
			anyWait = wait
		}
		if !at.After(now) {
			return
		}
		if earliest.IsZero() || at.Before(earliest) {
			earliest, earliestWait = at, wait
		}
	}
	considerClaude := func() {
		if claudeWait := s.limitWaitAt(ctx, b, claudeCLI, now); claudeWait != "" {
			consider(msTime(b.limits[claudeCLI].Until), claudeWait)
		}
		if !s.claudeQuotaLimitsOffQ(ctx, s.db.R, b.ownerID, now) {
			if until := s.quotaFullUntil(ctx, b.ownerID, now); until.After(now) {
				consider(until, fmt.Sprintf("%s's %s quota is full; the next round goes after %s", ownerName, cliLabel(claudeCLI), formatQuotaWait(until, now)))
			}
		}
		if until := s.auditSpent.untilCLI(now, b.ownerID, claudeCLI); until.After(now) {
			consider(until, fmt.Sprintf("%s's %s usage limit is active; the next round goes after %s", ownerName, cliLabel(claudeCLI), formatQuotaWait(until, now)))
		}
		if pr != nil {
			if hold := s.babysitHeld(ctx, b, pr); hold != nil && hold.Until.After(now) {
				consider(hold.Until, babysitQuotaWaitText(hold, now))
			}
		}
	}
	claudeHoldOrWait := func(runners []*Runner, hasRunners bool, runnersErr error) roundFallback {
		// Let WP-2460's resting flow hold the babysit when a quota hold is
		// active; otherwise hold with an explicit Claude wait so a doomed
		// Claude job is never enqueued.
		if pr != nil && s.babysitHeld(ctx, b, pr) != nil {
			return roundFallback{cli: plannedCLI, runners: runners, hasRunners: hasRunners, runnersErr: runnersErr}
		}
		considerClaude()
		fallback := fmt.Sprintf("%s's %s quota is exhausted; waiting to retry", ownerName, cliLabel(claudeCLI))
		return roundFallback{
			cli:          plannedCLI,
			fallbackWait: cmp(earliestWait, cmp(anyWait, fallback)),
			runners:      runners,
			hasRunners:   hasRunners,
			runnersErr:   runnersErr,
		}
	}

	if err != nil {
		if claudeExhausted {
			if readFault(err) {
				s.log.WarnContext(ctx, "read runners for babysit fallback", "babysit", b.ID, "owner", b.ownerID, "err", err)
			}
			if retryWait := s.gateRetryWait(b, "couldn't read runners: "+err.Error()); retryWait != "" {
				return roundFallback{cli: plannedCLI, fallbackWait: retryWait, runnersErr: err}
			}
			return claudeHoldOrWait(nil, false, err)
		}
		return roundFallback{cli: plannedCLI, runnersErr: err}
	}

	primaryReady := slices.ContainsFunc(runners, cliReady(plannedCLI))
	primaryLimit := s.limitWaitFor(ctx, b, plannedCLI, plannedModel)
	hasOpenLLMsOnline := slices.ContainsFunc(runners, opencodeOpenLLMsReady)
	var opencodeLimit string
	var opencodeFleetUntil time.Time
	var opencodeFleetBlocked bool
	if hasOpenLLMsOnline {
		opencodeLimit = s.limitWaitAt(ctx, b, "opencode", now)
		opencodeFleetUntil, opencodeFleetBlocked = s.opencodeNoBarActive(now)
	}
	openLLMsReadyNow := hasOpenLLMsOnline && opencodeLimit == "" && !opencodeFleetBlocked

	// Primary CLI can run right now (ready, not limited, not quota-exhausted, not held).
	if primaryReady && primaryLimit == "" && !claudeExhausted && claudeHold == nil {
		return roundFallback{cli: plannedCLI, runners: runners, hasRunners: true}
	}

	// Tier 1 fallback: free-only OpenLLMs capability-bar routing via opencode
	// (applies under any WP-2460 hold including live PauseGuard; WP-2870).
	if openLLMsReadyNow {
		return roundFallback{cli: "opencode", model: opencode.OpenLLMsCode, fellBack: true, runners: runners, hasRunners: true}
	}

	// Live PauseGuard (runaway-spend emergency brake) rests cleanly when Tier 1
	// free-only OpenLLMs is unavailable instead of cascading to Tier 2 paid/local
	// pools (WP-2460, WP-2999).
	if !claudeExhausted && claudeHold != nil && claudeHold.Kind == PauseGuard {
		return roundFallback{cli: plannedCLI, runners: runners, hasRunners: true}
	}

	if opencodeLimit != "" {
		consider(msTime(b.limits["opencode"].Until), opencodeLimit)
	} else if opencodeFleetBlocked {
		consider(opencodeFleetUntil, fmt.Sprintf("OpenLLMs has no model at the quality bar; retrying after %s", formatQuotaWait(opencodeFleetUntil, now)))
	}

	// Tier 2 fallback (exhausted or WP-2460 pace-held Claude): Antigravity local
	// fallback evaluated through the unified pool availability policy so a
	// single-pool Claude pace hold fails over to healthy Antigravity pools
	// instead of resting while alternate pools sit idle (WP-2973, WP-2999).
	if claudeExhausted || claudePaceHeld {
		hasClaude := slices.ContainsFunc(runners, func(r *Runner) bool { return runnerHasCLI(r, claudeCLI) })
		hasAG := slices.ContainsFunc(runners, func(r *Runner) bool { return runnerHasCLI(r, assessorCLI) })
		hasOpenLLMs := slices.ContainsFunc(runners, runnerHasOpenLLMsOpencode)
		agReady := slices.ContainsFunc(runners, cliReady(assessorCLI))

		if !agReady {
			if claudePaceHeld {
				return roundFallback{cli: plannedCLI, runners: runners, hasRunners: true}
			}
			if opencodeLimit != "" {
				if hasClaude {
					considerClaude()
				}
				return roundFallback{cli: "opencode", fallbackWait: cmp(earliestWait, cmp(anyWait, opencodeLimit)), runners: runners, hasRunners: true}
			}
			if !hasClaude && hasOpenLLMs {
				return roundFallback{cli: "opencode", runners: runners, hasRunners: true}
			}
			if !hasClaude && hasAG {
				return roundFallback{cli: assessorCLI, runners: runners, hasRunners: true}
			}
			if !hasClaude {
				return roundFallback{cli: plannedCLI, runners: runners, hasRunners: true}
			}
			return claudeHoldOrWait(runners, true, nil)
		}
		if hasClaude {
			considerClaude()
		}

		projectID := b.ownerProject
		if pr != nil {
			if pid, perr := s.attachedProject(ctx, s.db.R, pr.ForgeID, pr.Repo); perr == nil && pid != 0 {
				projectID = pid
			}
		}
		agSonnet := s.antigravitySonnetAuditModelFor(ctx, b.ownerID).Model
		agPrimary := quota.PoolCandidate{CLI: assessorCLI, Model: assessorModel, Pool: quotaPoolForCLI(assessorCLI, assessorModel), Family: "gemini"}
		agSecondary := quota.PoolCandidate{CLI: assessorCLI, Model: agSonnet, Pool: quotaPoolForCLI(assessorCLI, agSonnet), Family: "claude"}
		if r == rungBase {
			agPrimary, agSecondary = agSecondary, agPrimary
		}
		availMap := map[string]quota.PoolAvailability{
			agPrimary.Pool:   s.poolAvailabilityAt(ctx, s.db.R, b.ownerID, projectID, agPrimary.Pool, agPrimary.CLI, agPrimary.Model, b, runners, true, now),
			agSecondary.Pool: s.poolAvailabilityAt(ctx, s.db.R, b.ownerID, projectID, agSecondary.Pool, agSecondary.CLI, agSecondary.Model, b, runners, true, now),
		}
		if dec := quota.SelectAvailablePool(now, agPrimary, []quota.PoolCandidate{agSecondary}, availMap, quota.FallbackOptions{}); dec.Chosen != nil {
			why := "quota_exhausted"
			if claudePaceHeld {
				why = "pace_hold"
			}
			return roundFallback{cli: dec.Chosen.CLI, model: dec.Chosen.Model, fallbackWhy: why, fellBack: true, runners: runners, hasRunners: true}
		}
		for _, cand := range []quota.PoolCandidate{agPrimary, agSecondary} {
			avail := availMap[cand.Pool]
			if avail.Blocked() {
				reason := avail.Reason
				if avail.HoldKind == "full" && hasClaude {
					reason = fmt.Sprintf("%s's %s and %s quotas are full; the next round goes after %s",
						ownerName, cliLabel(claudeCLI), cliLabel(assessorCLI), formatQuotaWait(avail.Until, now))
				}
				consider(avail.Until, reason)
			}
		}
		// When Claude is only pace-held (not exhausted) and no Antigravity pool
		// is currently usable, fall back cleanly to WP-2460's resting flow.
		if claudePaceHeld {
			return roundFallback{cli: plannedCLI, runners: runners, hasRunners: true}
		}
		agLimited := fmt.Sprintf("%s's %s quota is limited; waiting to retry", ownerName, cliLabel(assessorCLI))
		return roundFallback{cli: assessorCLI, fallbackWait: cmp(earliestWait, cmp(anyWait, agLimited)), runners: runners, hasRunners: true}
	}

	// Non-exhausted primary (assessor or unexhausted Claude) without OpenLLMs ready.
	if primaryLimit != "" {
		if plannedCLI == assessorCLI {
			if w := s.limitWaitAt(ctx, b, assessorCLI, now); w != "" {
				consider(msTime(b.limits[assessorCLI].Until), w)
			}
			if w := s.limitWaitAt(ctx, b, QuotaPoolAntigravityGemini, now); w != "" {
				consider(msTime(b.limits[QuotaPoolAntigravityGemini].Until), w)
			}
		} else {
			consider(msTime(b.limits[plannedCLI].Until), primaryLimit)
		}
	}
	if earliestWait != "" || anyWait != "" {
		waitCLI := plannedCLI
		if primaryLimit == "" {
			waitCLI = "opencode"
		}
		return roundFallback{cli: waitCLI, fallbackWait: cmp(earliestWait, anyWait), runners: runners, hasRunners: true}
	}
	hasPrimary := slices.ContainsFunc(runners, func(r *Runner) bool { return runnerHasCLI(r, plannedCLI) })
	hasOpenLLMs := slices.ContainsFunc(runners, runnerHasOpenLLMsOpencode)
	if !hasPrimary && hasOpenLLMs {
		return roundFallback{cli: "opencode", runners: runners, hasRunners: true}
	}
	return roundFallback{cli: plannedCLI, runners: runners, hasRunners: true}
}

// roundRanCLI returns the CLI that executed historical round r. Pre-WP-2394
// assessor rounds stored Model=="opus" with an empty CLI and ran on Claude
// Code, so maker-family checks and usage-limit attribution treat them as
// Claude rather than Antigravity (WP-2394).
func roundRanCLI(r BabysitRound) string {
	if r.CLI != "" {
		return r.CLI
	}
	if !r.Assessor || r.Model == "opus" {
		return claudeCLI
	}
	return assessorCLI
}

// roundNeededCLI returns the CLI required to recover or re-dispatch round r
// now (WP-2394): post-WP-2394 assessor rounds always require Antigravity even
// if an older session handover has no CLI recorded, avoiding recovery loops on
// Claude-only owners.
func roundNeededCLI(r BabysitRound) string {
	if r.CLI != "" {
		return r.CLI
	}
	if r.Assessor {
		return assessorCLI
	}
	return claudeCLI
}

// cliLabel is a CLI's name as the unavailable and wait texts say it.
func cliLabel(cli string) string {
	switch {
	case cli == assessorCLI || strings.HasPrefix(cli, assessorCLI+":"):
		return "Antigravity"
	case cli == "opencode":
		return "OpenCode"
	case cli == modelselect.PoolOpenCodeGo:
		return "OpenCode Go"
	default:
		return "Claude Code"
	}
}

func runnerReadyForCLI(cli string) func(*Runner) bool {
	if cli == "opencode" {
		return opencodeOpenLLMsReady
	}
	return cliReady(cli)
}

func runnerHasForCLI(cli string) func(*Runner) bool {
	if cli == "opencode" {
		return runnerHasOpenLLMsOpencode
	}
	return func(r *Runner) bool { return runnerHasCLI(r, cli) }
}

// opencodeOpenLLMsReady reports whether r is online with opencode installed and
// OpenLLMs capability-bar routing configured (FeatureOpenLLMs, WP-2538).
// OpenLLMs routes disable OpenCode Zen and authenticate with the gateway API
// key, so opencode's Zen sign-in state does not block them.
func opencodeOpenLLMsReady(r *Runner) bool {
	return r.Online && runnerHasCLI(r, "opencode") && slices.Contains(r.Features, FeatureOpenLLMs)
}

func runnerHasOpenLLMsOpencode(r *Runner) bool {
	return runnerHasCLI(r, "opencode") && slices.Contains(r.Features, FeatureOpenLLMs)
}

// runnerUnavailableWhy explains why none of owner's runners can take a
// babysit round that runs on cli, distinguishing 0 registered runners, all
// runners offline, runner(s) with the CLI offline while another runner lacks
// it, online runners without it signed in, and online runners without it
// installed (WP-2152).
func runnerUnavailableWhy(cli, owner string, runners []*Runner) string {
	if len(runners) == 0 {
		return "no runner of " + owner + " is registered"
	}
	name := cliLabel(cli)
	var online, onlineHas, anyHas bool
	for _, r := range runners {
		has := runnerHasCLI(r, cli)
		if has {
			anyHas = true
		}
		if r.Online {
			online = true
			if has {
				onlineHas = true
			}
		}
	}
	switch {
	case !online && !anyHas:
		return "no runner of " + owner + " is online (and none has " + name + " installed)"
	case !online:
		return "no runner of " + owner + " is online"
	case onlineHas:
		return "no runner of " + owner + " has " + name + " signed in"
	case anyHas:
		return "no runner of " + owner + " with " + name + " is online"
	default:
		return "no online runner of " + owner + " has " + name + " installed"
	}
}

// runnerWaitText is the wait text while a round that runs on cli waits
// during babysitRunnerGrace for one of owner's runners to come online or
// sign in.
func runnerWaitText(cli, owner string, runners []*Runner) string {
	var online, onlineHas bool
	for _, r := range runners {
		if r.Online {
			online = true
			if runnerHasCLI(r, cli) {
				onlineHas = true
			}
		}
	}
	name := cliLabel(cli)
	if online && onlineHas {
		return runnerWaitPrefix + owner + " with " + name + " signed in to take the next round"
	}
	return runnerWaitPrefix + owner + " with " + name + " to come online to take the next round"
}

// projectFallbackRunnerOwner selects an active owner of projectID who has a
// registered runner capable of running cli (or any registered runner when cli
// is ""), preferring an owner with an online runner ready for cli, then one
// with a runner that has cli installed (tie-broken by user id). Returns 0 when
// no project owner has an eligible runner (WP-2152).
func (s *Service) projectFallbackRunnerOwner(ctx context.Context, projectID int64, cli string) (int64, error) {
	if projectID == 0 {
		return 0, nil
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT u.id FROM project_members m JOIN users u ON u.id = m.user_id
		WHERE m.project_id = ? AND m.role = 'owner' AND u.disabled = 0 ORDER BY m.user_id`, projectID)
	if err != nil {
		return 0, err
	}
	var owners []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		owners = append(owners, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()

	var bestID int64
	bestRank := 0
	for _, uid := range owners {
		runners, err := s.ownerRunners(ctx, uid)
		if err != nil {
			return 0, err
		}
		if len(runners) == 0 {
			continue
		}
		rank := 0
		for _, r := range runners {
			if cli == "" {
				if rank < 1 {
					rank = 1
				}
				if r.Online && rank < 3 {
					rank = 3
				}
				continue
			}
			if runnerHasCLI(r, cli) && rank < 2 {
				rank = 2
			}
			if runnerCLIReady(r, cli) && rank < 3 {
				rank = 3
			}
		}
		if rank > bestRank {
			bestRank = rank
			bestID = uid
			if bestRank == 3 {
				break
			}
		}
	}
	return bestID, nil
}

// resolveBabysitRunnerOwner keeps owner when they have at least one registered
// runner; when owner has 0 registered runners (such as a bot/service user), it
// falls back to an active owner of projectID who has a Claude-capable runner.
// If no project owner has one either, it returns owner unchanged so status
// messages report clearly whose runner is missing (WP-2152).
func (s *Service) resolveBabysitRunnerOwner(ctx context.Context, projectID, owner int64) (int64, error) {
	if owner == 0 || projectID == 0 {
		return owner, nil
	}
	runners, err := s.ownerRunners(ctx, owner)
	if err != nil {
		return 0, err
	}
	if len(runners) > 0 {
		return owner, nil
	}
	fb, err := s.projectFallbackBabysitOwner(ctx, projectID)
	if err != nil {
		return 0, err
	}
	if fb != 0 {
		return fb, nil
	}
	return owner, nil
}

// projectFallbackBabysitOwner picks a project owner with a Claude runner first,
// falling back to one with an OpenLLMs-configured opencode runner (WP-2538).
func (s *Service) projectFallbackBabysitOwner(ctx context.Context, projectID int64) (int64, error) {
	fb, err := s.projectFallbackRunnerOwner(ctx, projectID, claudeCLI)
	if err != nil || fb != 0 {
		return fb, err
	}
	return s.projectFallbackOpenLLMsOwner(ctx, projectID)
}

// projectFallbackOpenLLMsOwner picks an active project owner with an
// OpenLLMs-configured opencode runner (preferring an online ready one).
func (s *Service) projectFallbackOpenLLMsOwner(ctx context.Context, projectID int64) (int64, error) {
	if projectID == 0 {
		return 0, nil
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT u.id FROM project_members m JOIN users u ON u.id = m.user_id
		WHERE m.project_id = ? AND m.role = 'owner' AND u.disabled = 0 ORDER BY m.user_id`, projectID)
	if err != nil {
		return 0, err
	}
	var owners []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		owners = append(owners, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()

	var bestID int64
	bestRank := 0
	for _, uid := range owners {
		runners, err := s.ownerRunners(ctx, uid)
		if err != nil {
			return 0, err
		}
		rank := 0
		for _, r := range runners {
			if runnerHasOpenLLMsOpencode(r) && rank < 2 {
				rank = 2
			}
			if opencodeOpenLLMsReady(r) && rank < 3 {
				rank = 3
			}
		}
		if rank > bestRank {
			bestRank = rank
			bestID = uid
			if bestRank == 3 {
				break
			}
		}
	}
	return bestID, nil
}

// maybeRecoverBabysitOwner reassigns an active babysit whose current owner has
// 0 registered runners onto an eligible project owner who has a runner capable
// of taking cli (falling back to a Claude-capable owner if none carries cli).
// User-defined automations (Via == "automation" with StartedBy != "")
// stay pinned to the person who saved them (D17). Uses compare-and-set inside
// Service.write with an audit entry and EvBabysit event. Returns true when
// b.ownerID changed (WP-2152, WP-2394).
func (s *Service) maybeRecoverBabysitOwner(ctx context.Context, b *Babysit, pr *PullRequest, cli string) bool {
	if b == nil || b.JobID != 0 || pr == nil || pr.Outside {
		return false
	}
	if b.Via == "automation" && b.StartedBy != "" {
		return false
	}
	oldOwner := b.ownerID
	if oldOwner != 0 {
		runners, err := s.ownerRunners(ctx, oldOwner)
		if err != nil {
			if readFault(err) {
				s.log.WarnContext(ctx, "read runners to check babysit owner recovery", "babysit", b.ID, "owner", oldOwner, "err", err)
			}
			return false
		}
		if len(runners) > 0 {
			return false
		}
	}
	projectID, err := s.attachedProject(ctx, s.db.R, pr.ForgeID, pr.Repo)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read project for babysit owner recovery", "repo", pr.Repo, "number", pr.Number, "err", err)
		}
		return false
	}
	wantCLI := cmp(cli, claudeCLI)
	fb, err := s.projectFallbackRunnerOwner(ctx, projectID, wantCLI)
	if err == nil && fb == 0 {
		fb, err = s.projectFallbackOpenLLMsOwner(ctx, projectID)
	}
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read project fallback runner owner", "project", projectID, "babysit", b.ID, "err", err)
		}
		return false
	}
	if fb == 0 || fb == oldOwner {
		return false
	}
	var updated bool
	var newRef UserRef
	err = s.write(ctx, SystemActor(), func(t *tx) error {
		u, err := s.userByID(ctx, t, fb)
		if err != nil {
			return err
		}
		res, err := t.ExecContext(ctx, `UPDATE babysits SET owner_id = ?, owner_project_id = ?, updated_at = ? WHERE id = ? AND ended_at IS NULL AND owner_id = ?`,
			fb, projectID, s.nowMS(), b.ID, oldOwner)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		updated = true
		newRef = u.Ref()
		t.audit(AuditEntry{
			Action:    "pr.babysit",
			ProjectID: projectID,
			Target:    fmt.Sprintf("%s#%d", pr.Repo, pr.Number),
			Detail:    fmt.Sprintf("recovered runner owner from %s to %s (0 runners registered)", cmp(b.Owner.Username, fmt.Sprintf("#%d", oldOwner)), u.Username),
		})
		t.emit(&Event{Kind: EvBabysit, ProjectID: projectID, Old: b.State, New: b.State, Data: prEventData(pr, map[string]any{"babysit": b.ID, "owner_id": fb})})
		return nil
	})
	if err != nil {
		s.log.WarnContext(ctx, "recover babysit runner owner", "babysit", b.ID, "from", oldOwner, "to", fb, "err", err)
		return false
	}
	if !updated {
		return false
	}
	// fb is projectID's fallback owner, so is held to it (WP-2190).
	b.ownerID, b.ownerProject = fb, projectID
	b.Owner = newRef
	s.log.InfoContext(ctx, "babysit recovered onto project runner owner", "repo", pr.Repo, "number", pr.Number, "babysit", b.ID, "from", oldOwner, "to", fb)
	return true
}

// isProjectEditor reports whether userID is an active owner or editor of
// projectID.
func (s *Service) isProjectEditor(ctx context.Context, projectID, userID int64) (bool, error) {
	if projectID == 0 || userID == 0 {
		return false, nil
	}
	var n int
	err := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM project_members m JOIN users u ON u.id = m.user_id
		WHERE m.project_id = ? AND m.user_id = ? AND m.role IN ('owner','editor') AND u.disabled = 0`, projectID, userID).Scan(&n)
	return n > 0, err
}

// optInAuthorAllowed enforces D14 guards before honoring any editor opt-in:
// the forge author must be non-empty, must not be the forge's mirror account,
// and must match pr.Author when pr.Author is set (rejecting mirror copies and
// spoofed PR-body authors).
func optInAuthorAllowed(f *Forge, pr *PullRequest, fp *ForgePR) bool {
	if f == nil || fp == nil || pr == nil || pr.Outside || strings.TrimSpace(fp.Author) == "" {
		return false
	}
	if f.MirrorAccount != "" && strings.EqualFold(fp.Author, f.MirrorAccount) {
		return false
	}
	if pr.Author != "" && !strings.EqualFold(pr.Author, fp.Author) {
		return false
	}
	return true
}

// isForgeAgentAccount reports whether fp.Author is an admin-configured agent or
// service login on f (forge_people with user_id IS NULL), excluding the forge's
// mirror account and mirror copies whose PR author differs from the forge login.
func (s *Service) isForgeAgentAccount(ctx context.Context, f *Forge, pr *PullRequest, fp *ForgePR) (bool, error) {
	if !optInAuthorAllowed(f, pr, fp) {
		return false, nil
	}
	var n int
	err := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM forge_people WHERE forge_id = ? AND login = ? COLLATE NOCASE AND user_id IS NULL`, f.ID, fp.Author).Scan(&n)
	return n > 0, err
}

// babysitGateFor is the dispatch-time runner gate with awareness of explicit
// editor opt-in and admin-configured forge agent accounts (WP-2152). Forks,
// unknown HeadRepo and outside PRs are always refused (D14). An agent's pull
// request (pr.Agent) needs only its branch in the repository, as before
// WP-2152: whoever pushed that branch can push to the repository. Editor
// opt-in is never honored for the forge's mirror account or a mirror copy
// (optInAuthorAllowed). With a babysit whose runner owner Waypoint picked,
// that owner must still be allowed the work (babysitOwnerAccess), so every
// round, recovery and held push that asks the gate asks that too.
func (s *Service) babysitGateFor(ctx context.Context, b *Babysit, pr *PullRequest) (why string, transient bool) {
	if why, transient := s.babysitOwnerAccess(ctx, b); why != "" {
		return why, transient
	}
	return s.babysitGateCheck(ctx, b, pr, false)
}

// babysitOwnerAccess is whether b's rounds may still go to its owner's
// runners when Waypoint, not the owner, put them there (WP-2190): the owner
// is enabled and a member of the project recorded with b (ownerProject). ""
// when allowed, or when the owner started b on their own runner (WP-2204).
func (s *Service) babysitOwnerAccess(ctx context.Context, b *Babysit) (why string, transient bool) {
	if b == nil || b.ownerID == 0 || b.ownerProject == 0 {
		return "", false
	}
	_, why, transient = s.runnerOwnerAccess(ctx, b.ownerID, b.ownerProject)
	return why, transient
}

// babysitOwnerProject is the project a babysit's runner owner must stay a
// member of when Waypoint picked them rather than they started it on their
// own runner (an automation's saver from a rule with no project, an armer,
// a project's fallback owner, an author): of the projects pr's repository
// is attached to, the first they are a member of, or else the first (WP-2190).
// 0 for a repository attached to none.
func (s *Service) babysitOwnerProject(ctx context.Context, q queryer, pr *PullRequest, owner int64) (int64, error) {
	var id int64
	err := q.QueryRowContext(ctx, `SELECT r.project_id FROM project_repos r WHERE r.forge_id = ? AND r.repo = ? COLLATE NOCASE
		ORDER BY EXISTS (SELECT 1 FROM project_members m WHERE m.project_id = r.project_id AND m.user_id = ?) DESC, r.project_id LIMIT 1`,
		pr.ForgeID, pr.Repo, owner).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

// babysitStartGate is the up-front gate run by StartBabysit: refuses explicit
// forks, outside PRs, mirror copies, and unauthorized authors immediately,
// while allowing PRs whose forge GetPR omits HeadRepo to start watching CI and
// review comments (dispatch-time babysitGateFor still refuses empty HeadRepo
// before any runner job is queued).
func (s *Service) babysitStartGate(ctx context.Context, b *Babysit, pr *PullRequest) (why string, transient bool) {
	return s.babysitGateCheck(ctx, b, pr, true)
}

func (s *Service) babysitGateCheck(ctx context.Context, b *Babysit, pr *PullRequest, allowUnknownHeadRepo bool) (why string, transient bool) {
	f, err := s.forgeByID(ctx, pr.ForgeID)
	cl, ok := s.Forges.(ForgePRs)
	if err != nil || !ok {
		return "Waypoint can't read the pull request from its forge to check who wrote it", true
	}
	fp, err := cl.GetPR(ctx, f, pr.Repo, pr.Number)
	if err != nil {
		return "Waypoint couldn't read the pull request from its forge to check who wrote it", true
	}
	headRepo := headRepoOf(fp, pr.Repo)
	isFork := isForkPR(fp, pr.Repo)
	unknownHead := !isFork && headRepo == "" && !allowUnknownHeadRepo
	if isFork || unknownHead {
		if pr.Agent != "" {
			return "it comes from a fork, and a round pushes to a branch of the repository itself", false
		}
		return "this pull request comes from a fork (or its source repository isn't known), and a fork's text isn't handed to a coding agent on a runner; use a provider model for it", false
	}
	if pr.Outside {
		return "this pull request is from outside and must be approved by a person before babysitting", false
	}
	if pr.Agent != "" {
		return "", false
	}
	projectID, err := s.attachedProject(ctx, s.db.R, pr.ForgeID, pr.Repo)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read the project to check a pull request's runner", "repo", pr.Repo, "number", pr.Number, "err", err)
		}
		return "Waypoint couldn't read which project the pull request belongs to, to check its runner", true
	}
	// When allowUnknownHeadRepo is true and headRepo is empty, pass pr.Repo
	// to runnerGate only for the author-membership check; dispatch still runs
	// with the real fp.
	checkFP := fp
	if allowUnknownHeadRepo && headRepo == "" {
		cp := *fp
		cp.HeadRepo = pr.Repo
		checkFP = &cp
	}
	gateWhy := s.runnerGateFor(ctx, pr.ForgeID, projectID, pr.Repo, checkFP)
	if gateWhy == "" {
		return "", false
	}
	if b != nil && b.Via != "automation" && b.StartedBy != "" && b.ownerID != 0 && optInAuthorAllowed(f, pr, fp) {
		editor, err := s.isProjectEditor(ctx, projectID, b.ownerID)
		if err != nil {
			if readFault(err) {
				s.log.WarnContext(ctx, "read whether babysit owner is a project editor", "project", projectID, "owner", b.ownerID, "err", err)
			}
			return "Waypoint couldn't read whether the babysit owner can edit this project", true
		}
		if editor {
			// A person directly opting in via wp pr babysit or web Start approves
			// running this in-repo, non-outside, non-mirror PR on their own runner (D17).
			if b.Agent == "" {
				return "", false
			}
			// An agent opting in on behalf of an editor is allowed only when the
			// forge author is an admin-configured non-mirror agent/service account.
			agentAcct, err := s.isForgeAgentAccount(ctx, f, pr, fp)
			if err != nil {
				if readFault(err) {
					s.log.WarnContext(ctx, "read whether forge author is an agent account", "forge", f.ID, "author", fp.Author, "err", err)
				}
				return "Waypoint couldn't read whether the pull request author is a configured agent account", true
			}
			if agentAcct {
				return "", false
			}
		}
	}
	return gateWhy, false
}

// isRecoverableHandoverWhy is a legacy fallback for session-handed-over rounds
// recorded before BabysitRound.Recoverable existed.
func isRecoverableHandoverWhy(why string) bool {
	return strings.Contains(why, "no runner of") ||
		strings.Contains(why, "no online runner of") ||
		strings.Contains(why, "isn't a member") ||
		strings.Contains(why, "couldn't read") ||
		strings.Contains(why, "can't read")
}

// isRecoverableSessionRound reports whether a session-handed-over round failed
// for a runner- or gate-unavailability reason that can recover automatically
// once a runner becomes available.
func isRecoverableSessionRound(r BabysitRound) bool {
	return r.Recoverable || isRecoverableHandoverWhy(r.Why)
}

// canRecoverSessionRound reports whether a babysit whose last round fell back
// to "session" (and whose session is no longer active) can now recover onto an
// eligible runner (WP-2152). It only reads: the caller moves a 0-runner owner
// onto the project fallback owner first (maybeRecoverBabysitOwner) and passes
// whether it did, so the gate and runner checks here see the owner whose
// runner the round would go to.
func (s *Service) canRecoverSessionRound(ctx context.Context, b *Babysit, pr *PullRequest, last BabysitRound, recoveredOwner bool) (bool, error) {
	if why, _ := s.babysitGateFor(ctx, b, pr); why != "" {
		return false, nil
	}
	if !recoveredOwner && !isRecoverableSessionRound(last) {
		return false, nil
	}
	runners, err := s.ownerRunners(ctx, b.ownerID)
	if err != nil {
		return false, err
	}
	needed := roundNeededCLI(last)
	if slices.ContainsFunc(runners, runnerReadyForCLI(needed)) && s.limitWait(ctx, b, needed) == "" && (needed != claudeCLI || !s.claudeQuotaExhausted(ctx, b)) {
		return true, nil
	}
	if slices.ContainsFunc(runners, opencodeOpenLLMsReady) && s.limitWait(ctx, b, "opencode") == "" {
		return true, nil
	}
	if needed == claudeCLI && !last.Assessor && s.claudeQuotaExhausted(ctx, b) {
		fb := s.resolveRoundFallbackInfo(ctx, b, pr, rungBase)
		if fb.fellBack && fb.fallbackWait == "" {
			return true, nil
		}
	}
	return false, nil
}

// strandedSessionWait builds a clear needs_person wait message when a round
// fell back to "session" but there is no active session to receive it.
func (s *Service) strandedSessionWait(ctx context.Context, b *Babysit, pr *PullRequest, last BabysitRound) string {
	reason, _ := s.babysitGateFor(ctx, b, pr)
	if reason == "" {
		runners, err := s.ownerRunners(ctx, b.ownerID)
		if err != nil {
			if readFault(err) {
				s.log.WarnContext(ctx, "read runners for stranded babysit wait", "babysit", b.ID, "owner", b.ownerID, "err", err)
			}
		} else if cli := roundNeededCLI(last); !slices.ContainsFunc(runners, runnerReadyForCLI(cli)) && !slices.ContainsFunc(runners, opencodeOpenLLMsReady) {
			reason = runnerUnavailableWhy(cli, cmp(b.Owner.DisplayName, "its owner"), runners)
		}
	}
	if reason == "" {
		reason = cmp(last.Why, "no runner available")
	}
	return fmt.Sprintf("round %d needs a person (no live session): %s", last.N, reason)
}

// memberByForgeAuthor finds an active owner or editor of projectID matching
// login by Waypoint username.
func (s *Service) memberByForgeAuthor(ctx context.Context, projectID int64, login string) (int64, error) {
	if projectID == 0 || login == "" {
		return 0, nil
	}
	var id int64
	err := s.db.R.QueryRowContext(ctx, `SELECT u.id FROM project_members m JOIN users u ON u.id = m.user_id
		WHERE m.project_id = ? AND m.role IN ('owner','editor') AND u.disabled = 0 AND u.username = ? COLLATE NOCASE`, projectID, login).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

// babysitStartedAgent returns the value stored in babysits.started_agent:
// empty for a direct person action (actor.ActsAsPerson()), a system or
// automation actor, or an actor with no user; non-empty for any agent, MCP,
// AgentEnv, Session, or scoped-token actor of a user, so empty started_agent
// cannot be spoofed to bypass person-direct opt-in (WP-2152). An actor with
// no user also leaves started_by empty, and the gate honors opt-in only on a
// non-empty started_by, so its empty started_agent opts nothing in.
func babysitStartedAgent(actor *Actor) string {
	if actor == nil || actor.Automation != nil || actor.User == nil || actor.User.ID == 0 {
		return ""
	}
	if actor.ActsAsPerson() {
		return ""
	}
	return cmp(actor.Agent, cmp(actor.AgentName(), "agent"))
}

// cancelHandoverMessage withdraws any queued session_messages handover notice
// for round n when a runner round supersedes a stale/dead session (WP-2152).
func (s *Service) cancelHandoverMessage(ctx context.Context, babysitID, sessionID int64, roundN int) {
	if sessionID == 0 || roundN <= 0 {
		return
	}
	key := fmt.Sprintf("babysit:%d:handed@%d", babysitID, roundN)
	if _, err := s.writeRows(ctx, `UPDATE session_messages SET state = 'cancelled' WHERE session_id = ? AND state = 'queued' AND step_key = ?`, sessionID, key); err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "cancel superseded handover message", "babysit", babysitID, "session", sessionID, "key", key, "err", err)
		}
	}
}
