package core

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/quota"
)

const (
	// opencodeFleetNoBarCooldown is the shared fleet-wide cooldown recorded
	// when OpenLLMs answers 503 no_model_at_bar to an opencode fallback job,
	// preventing every sibling babysitter from independently burning rounds
	// into the same outage (WP-2999).
	opencodeFleetNoBarCooldown = 5 * time.Minute

	// defaultNoBarCooldown is the bounded fallback cooldown applied when a
	// gateway returns HTTP 503 no_model_at_bar without a usable Retry-After
	// header (WP-2999).
	defaultNoBarCooldown = 5 * time.Minute

	// helperNoBarCooldown is the short shared per-bar cooldown for audit
	// helper calls after a 503 no_model_at_bar refusal (WP-2999).
	helperNoBarCooldown = 5 * time.Minute

	// floorBarParkDuration is the bounded TTL used when parking reviewFloorBar
	// after a gateway no_model_at_bar refusal so audits do not repeatedly
	// clone/pack/upload into an active floor outage (WP-2999).
	floorBarParkDuration = 5 * time.Minute
)

// fleetRecoveryPoolOverride is a bounded one-shot pool override set by Layer 2
// fleet recovery when a resting babysit has an idle healthy alternate pool
// (WP-2999).
type fleetRecoveryPoolOverride struct {
	cli     string
	model   string
	expires time.Time
}

// noteOpencodeNoBar records a short fleet-wide OpenLLMs no_model_at_bar
// cooldown so sibling babysitters skip straight to Tier 2 Antigravity instead
// of each failing opencode rounds independently (WP-2999).
func (s *Service) noteOpencodeNoBar(until time.Time) {
	now := s.now()
	if !until.After(now) {
		until = now.Add(opencodeFleetNoBarCooldown)
	}
	s.opencodeNoBarMu.Lock()
	if until.After(s.opencodeNoBarUntil) {
		s.opencodeNoBarUntil = until
	}
	s.opencodeNoBarMu.Unlock()
}

// opencodeNoBarActive reports whether the fleet-wide opencode no_model_at_bar
// cooldown is currently active, returning its lift time.
func (s *Service) opencodeNoBarActive(now time.Time) (time.Time, bool) {
	s.opencodeNoBarMu.Lock()
	until := s.opencodeNoBarUntil
	s.opencodeNoBarMu.Unlock()
	if until.After(now) {
		return until, true
	}
	return time.Time{}, false
}

// noteHelperBarCooldown parks audit helper calls for bar after a 503
// no_model_at_bar response so new audit jobs don't re-probe an empty floor.
func (s *Service) noteHelperBarCooldown(bar string, wait time.Duration) {
	key := strings.ToLower(strings.TrimSpace(bar))
	if key == "" {
		key = "default"
	}
	if wait <= 0 || wait > maxBusyWait {
		wait = helperNoBarCooldown
	}
	until := s.now().Add(wait)
	s.helperBarMu.Lock()
	if s.helperBarUntil == nil {
		s.helperBarUntil = make(map[string]time.Time)
	}
	if until.After(s.helperBarUntil[key]) {
		s.helperBarUntil[key] = until
	}
	s.helperBarMu.Unlock()
}

// helperBarCooldownUntil returns the active cooldown expiry for helper bar if
// any.
func (s *Service) helperBarCooldownUntil(bar string, now time.Time) (time.Time, bool) {
	key := strings.ToLower(strings.TrimSpace(bar))
	if key == "" {
		key = "default"
	}
	s.helperBarMu.Lock()
	until := s.helperBarUntil[key]
	if !until.IsZero() && !until.After(now) {
		delete(s.helperBarUntil, key)
		until = time.Time{}
	}
	s.helperBarMu.Unlock()
	return until, until.After(now)
}

// poolAvailabilityAt evaluates the canonical Layer 1 availability of pool for
// (ownerID, projectID) at now, consolidating runtime limits, fleet cooldowns,
// auditSpent, >=99% exhaustion, and WP-2460 pace/guard holds behind one
// cohesive interface (WP-2999, WP-ADR151).
func (s *Service) poolAvailabilityAt(ctx context.Context, q queryer, ownerID, projectID int64, pool, cli, model string, b *Babysit, runners []*Runner, runnerReady bool, now time.Time) quota.PoolAvailability {
	out := quota.PoolAvailability{
		Pool:        pool,
		State:       quota.PoolAvailable,
		RunnerReady: runnerReady,
	}
	ownerName := "its owner"
	if b != nil && b.Owner.DisplayName != "" {
		ownerName = b.Owner.DisplayName
	}

	if pool == "opencode" || cli == "opencode" {
		if b != nil {
			if w := s.limitWaitAt(ctx, b, "opencode", now); w != "" {
				out.State = quota.PoolExhausted
				out.HoldKind = "runtime_limit"
				out.Reason = w
				out.Until = msTime(b.limits["opencode"].Until)
				return out
			}
		}
		if until, active := s.opencodeNoBarActive(now); active {
			out.State = quota.PoolExhausted
			out.HoldKind = "fleet_no_bar"
			out.Reason = fmt.Sprintf("OpenLLMs has no model at the quality bar; retrying after %s", formatQuotaWait(until, now))
			out.Until = until
			return out
		}
		return out
	}

	// 1. Per-babysit runtime limits (CLI-level and pool-level). For Antigravity,
	// CLI-level b.limits["antigravity"] tracks the Gemini assessor pool only and
	// must not block the independent antigravity:3p Sonnet pool (WP-2514).
	if b != nil {
		if cli != "" && (cli != assessorCLI || pool == QuotaPoolAntigravityGemini) {
			if w := s.limitWaitAt(ctx, b, cli, now); w != "" {
				out.State = quota.PoolExhausted
				out.HoldKind = "runtime_limit"
				out.Reason = w
				out.Until = msTime(b.limits[cli].Until)
				return out
			}
		}
		if pool != "" {
			if w := s.limitWaitAt(ctx, b, pool, now); w != "" {
				out.State = quota.PoolExhausted
				out.HoldKind = "runtime_limit"
				out.Reason = w
				out.Until = msTime(b.limits[pool].Until)
				return out
			}
		}
	}

	// 2. In-memory auditSpent (recent runtime limit observed by any job).
	if ownerID != 0 && cli != "" {
		var until time.Time
		if model != "" {
			until = s.auditSpent.untilModel(now, ownerID, cli, model)
		} else {
			until = s.auditSpent.untilCLI(now, ownerID, cli)
		}
		if until.After(now) {
			out.State = quota.PoolExhausted
			out.HoldKind = "spent"
			out.Reason = fmt.Sprintf("%s's %s usage limit is active; the next round goes after %s", ownerName, cliLabel(cli), formatQuotaWait(until, now))
			out.Until = until
			return out
		}
	}

	// 3. >=99% quota exhaustion in quota_samples (respecting quotaOffUntil for Claude).
	if ownerID != 0 && pool != "" {
		skipFull := pool == QuotaPoolClaude && s.claudeQuotaLimitsOffQ(ctx, q, ownerID, now)
		if !skipFull {
			if until := s.quotaFullUntilPool(ctx, ownerID, pool, now); until.After(now) {
				out.State = quota.PoolExhausted
				out.HoldKind = "full"
				out.Reason = fmt.Sprintf("%s's %s quota is full; the next round goes after %s", ownerName, cliLabel(cli), formatQuotaWait(until, now))
				out.Until = until
				return out
			}
		}
	}

	// 4. WP-2460 pace / ceiling / live guard holds (PauseGuard, PauseFiveHour, PauseWeekMax, PauseWeek).
	if ownerID != 0 && pool != "" {
		if hold, err := s.poolQuotaHoldFor(ctx, q, ownerID, projectID, pool); err != nil {
			if readFault(err) {
				s.log.WarnContext(ctx, "read quota pool availability", "owner", ownerID, "project", projectID, "pool", pool, "err", err)
			}
		} else if hold != nil {
			out.State = quota.PoolPaceHeld
			out.HoldKind = hold.Kind
			out.Reason = babysitQuotaWaitText(hold, now)
			out.Until = hold.Until
			return out
		}
	}

	// Suppress unused runners warning while keeping signature uniform for future runner-level pool capacity.
	_ = runners
	return out
}

// antigravityFallbackAuditModels returns ownerID's eligible high-capability
// Antigravity audit models (Gemini Neon first for cross-family diversity with
// Claude, then Antigravity Claude Sonnet) that are currently usable according
// to the unified pool availability policy (WP-2999).
func (s *Service) antigravityFallbackAuditModels(ctx context.Context, ownerID, projectID int64, authorModel string, now time.Time) []AgentModel {
	if ownerID == 0 {
		return nil
	}
	runners, err := s.ownerRunners(ctx, ownerID)
	if err != nil {
		return nil
	}
	agReady := slices.ContainsFunc(runners, func(r *Runner) bool {
		return r.Online && !s.runnerDraining(r) && runnerCanTake(r, jobNeeds{kind: JobAudit, cli: assessorCLI})
	})
	if !agReady {
		return nil
	}
	authorFam := modelFamilyOf(authorModel)
	candidates := []AgentModel{
		antigravityAuditModel,
		s.antigravitySonnetAuditModelFor(ctx, ownerID),
	}
	var out []AgentModel
	for _, m := range candidates {
		if m.CLI == "" || m.Model == "" {
			continue
		}
		if authorFam != "" && strings.EqualFold(modelFamilyOf(auditModelName(m)), authorFam) {
			continue
		}
		pool := auditQuotaPool(m)
		avail := s.poolAvailabilityAt(ctx, s.db.R, ownerID, projectID, pool, m.CLI, m.Model, nil, runners, true, now)
		if avail.Usable() {
			out = append(out, m)
		}
	}
	return out
}
