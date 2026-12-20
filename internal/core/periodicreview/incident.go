package periodicreview

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"time"
)

// IncidentSignal is one critical deterministic operational stall detected by
// Waypoint's zero-LLM stall checks (WP-2568).
type IncidentSignal struct {
	Code       string `json:"code"`
	Key        string `json:"key"`
	Scope      string `json:"scope"`    // "project" or "fleet"
	Severity   string `json:"severity"` // "high"
	Repo       string `json:"repo,omitempty"`
	Base       string `json:"base,omitempty"`
	ProjectKey string `json:"project_key,omitempty"`
	PRNumber   int    `json:"pr_number,omitempty"`
	Summary    string `json:"summary"`
	Detail     string `json:"detail,omitempty"`
	Next       string `json:"next,omitempty"`
}

// IncidentAssessment summarizes the deterministic operational stall signals
// active at a point in time, along with a stable fingerprint for anti-storm
// deduplication and cooldown.
type IncidentAssessment struct {
	Triggered   bool             `json:"triggered"`
	Fingerprint string           `json:"fingerprint,omitempty"`
	Summary     string           `json:"summary,omitempty"`
	Signals     []IncidentSignal `json:"signals,omitempty"`
}

// Minimum stall ages before triggering an out-of-band incident review,
// avoiding transient rate-limit blips and freshly-armed PR races.
const (
	BabysitterQuotaStallMinAgeSec = 30 * 60
	NoBabysitterMinAgeSec         = 15 * 60
	UrgentPRStallMinAgeSec        = 20 * 60
)

func hasUrgentPRStall(u UrgentPRStall) bool {
	if u.Repo == "" || u.Number <= 0 {
		return false
	}
	if u.Reason == "audit_retry_loop" && u.AuditRetries >= 2 {
		return true
	}
	return u.WaitSec >= UrgentPRStallMinAgeSec
}

// EvaluateIncident deterministically evaluates a Snapshot's merge-line,
// babysitter, and recent-audit signals to decide whether an out-of-band admin
// review should be triggered. Returns nil when healthy (zero critical stalls).
func EvaluateIncident(s *Snapshot) *IncidentAssessment {
	if s == nil {
		return nil
	}
	var signals []IncidentSignal
	seenKey := map[string]bool{}
	add := func(sig IncidentSignal) {
		if sig.Key == "" || seenKey[sig.Key] {
			return
		}
		seenKey[sig.Key] = true
		// Every signal's text is built from forge- and babysitter-supplied
		// strings (PR titles, wait reasons, repo and branch names). Sanitize it
		// here, at the one place a signal is recorded, so the stored assessment
		// is single-line and tag-safe for every reader (prompt, CLI, web, logs),
		// not only for the ones that remember to sanitize when rendering.
		sig.Summary = sanitizeUntrustedLine(sig.Summary)
		sig.Detail = sanitizeUntrustedLine(sig.Detail)
		sig.Next = sanitizeUntrustedLine(sig.Next)
		signals = append(signals, sig)
	}

	evalLine := func(scope string, l MergeLineStatus) {
		where := l.Repo
		if l.Base != "" && l.Base != "main" {
			where += " " + l.Base
		}
		repoKey := strings.ToLower(strings.TrimSpace(l.Repo))
		baseKey := strings.TrimSpace(l.Base)
		if baseKey == "" {
			baseKey = "main"
		}

		// Use one canonical key per (repo, base, front_pr) across FrontWaiting ->
		// Stalled escalation so the same stalled front PR never double-triggers
		// when crossing from 45m front_waiting to 60m stalled.
		if l.Stalled && l.FrontPR > 0 {
			behind := max(0, l.Moving-1)
			detail := fmt.Sprintf("#%d %s (%s for %s): %s",
				l.FrontPR, l.FrontTitle, strings.ReplaceAll(l.FrontState, "_", " "),
				formatStallDuration(l.FrontWaitSec), cmpStr(l.FrontWait, "no wait recorded"))
			add(IncidentSignal{
				Code:       "merge_line_stalled",
				Key:        fmt.Sprintf("line_stall:%s:%s:#%d", repoKey, baseKey, l.FrontPR),
				Scope:      scope,
				Severity:   "high",
				Repo:       l.Repo,
				Base:       baseKey,
				ProjectKey: l.ProjectKey,
				PRNumber:   l.FrontPR,
				Summary: fmt.Sprintf("%s merge line stalled: front #%d held %s with %d waiting behind (%d armed)",
					where, l.FrontPR, formatStallDuration(l.AtFrontSec), behind, l.Armed),
				Detail: detail,
				Next:   fmt.Sprintf("wp pr babysit %d -p %s --status", l.FrontPR, l.Repo),
			})
		} else if l.LineFrozen && l.Armed > 0 {
			add(IncidentSignal{
				Code:       "merge_line_frozen",
				Key:        fmt.Sprintf("line_blocked:%s:%s", repoKey, baseKey),
				Scope:      scope,
				Severity:   "high",
				Repo:       l.Repo,
				Base:       baseKey,
				ProjectKey: l.ProjectKey,
				Summary: fmt.Sprintf("%s merge line frozen: %d armed PR(s), 0 moving (resting=%d, no_babysitter=%d, gave_up=%d, unwatched=%d)",
					where, l.Armed, l.Resting, l.NoBabysitterCount, l.GaveUpCount, l.Unwatched),
				Detail: fmt.Sprintf("Oldest armed blockage held %s; no PR can advance.", formatStallDuration(l.AtFrontSec)),
				Next:   "wp ci doctor",
			})
		} else if l.FrontWaiting && l.Moving >= 2 && l.FrontPR > 0 {
			add(IncidentSignal{
				Code:       "merge_line_front_waiting",
				Key:        fmt.Sprintf("line_stall:%s:%s:#%d", repoKey, baseKey, l.FrontPR),
				Scope:      scope,
				Severity:   "high",
				Repo:       l.Repo,
				Base:       baseKey,
				ProjectKey: l.ProjectKey,
				PRNumber:   l.FrontPR,
				Summary: fmt.Sprintf("%s front #%d waiting %s with %d PR(s) queued behind",
					where, l.FrontPR, formatStallDuration(l.FrontWaitSec), l.Moving-1),
				Detail: fmt.Sprintf("%s: %s", strings.ReplaceAll(l.FrontState, "_", " "), cmpStr(l.FrontWait, "no wait recorded")),
				Next:   fmt.Sprintf("wp pr babysit %d -p %s --status", l.FrontPR, l.Repo),
			})
		}

		noBabysitMature := l.NoBabysitterOldestSec >= NoBabysitterMinAgeSec
		if noBabysitMature && (l.NoBabysitterCount >= 2 || (l.NoBabysitterCount >= 1 && l.Moving == 0 && !l.LineFrozen)) {
			// Share line_blocked key when Moving == 0 so escalating to LineFrozen keeps the same fingerprint.
			nbKey := fmt.Sprintf("no_babysitter:%s:%s", repoKey, baseKey)
			if l.Moving == 0 {
				nbKey = fmt.Sprintf("line_blocked:%s:%s", repoKey, baseKey)
			}
			add(IncidentSignal{
				Code:       "merge_line_no_babysitter",
				Key:        nbKey,
				Scope:      scope,
				Severity:   "high",
				Repo:       l.Repo,
				Base:       baseKey,
				ProjectKey: l.ProjectKey,
				Summary: fmt.Sprintf("%s has %d armed PR(s) with no eligible babysitter or runner",
					where, l.NoBabysitterCount),
				Detail: formatPRNumberList("PRs", l.NoBabysitterPRs),
				Next:   "wp ci doctor",
			})
		}
	}

	for _, l := range s.CI.MergeLines {
		evalLine("project", l)
	}
	for _, l := range s.CI.FleetMergeLines {
		evalLine("fleet", l)
	}

	evalUrgent := func(scope string, u UrgentPRStall) {
		if !hasUrgentPRStall(u) {
			return
		}
		repoKey := strings.ToLower(strings.TrimSpace(u.Repo))
		baseKey := strings.TrimSpace(u.Base)
		if baseKey == "" {
			baseKey = "main"
		}
		// One canonical key per (repo, pr_number) so flipping between
		// usage_limit_wait / audit_retry_loop / failed_check keeps a stable
		// fingerprint and respects anti-storm backoff.
		add(IncidentSignal{
			Code:       "urgent_pr_stalled",
			Key:        fmt.Sprintf("urgent_pr:%s:#%d", repoKey, u.Number),
			Scope:      scope,
			Severity:   "high",
			Repo:       u.Repo,
			Base:       baseKey,
			ProjectKey: u.ProjectKey,
			PRNumber:   u.Number,
			Summary: fmt.Sprintf("ci-urgent PR %s#%d stalled (%s for %s)",
				u.Repo, u.Number, cmpStr(u.Reason, "stalled"), formatStallDuration(u.WaitSec)),
			Detail: fmt.Sprintf("#%d %s (babysit=%s, ci=%s, gate_open=%d): %s",
				u.Number, u.Title, cmpStr(u.BabysitState, "none"), cmpStr(u.CIState, "none"), u.GateOpen, cmpStr(u.Detail, "stalled outside merge line")),
			Next: fmt.Sprintf("wp pr show %d -p %s && wp pr babysit %d -p %s --status", u.Number, u.Repo, u.Number, u.Repo),
		})
	}
	for _, u := range s.CI.UrgentPRStalls {
		evalUrgent("project", u)
	}
	for _, u := range s.CI.FleetUrgentPRStalls {
		evalUrgent("fleet", u)
	}

	// Babysitter quota pause clustering: prefer fleet aggregate when it
	// triggers (avoiding duplicate signals), but still evaluate project-scoped
	// stalls when fleet-wide counts are diluted by healthy projects.
	evalBabysitters := func(scope string, bh BabysitterHealth) bool {
		if !hasBabysitterQuotaStall(bh) {
			return false
		}
		clis := slices.Clone(bh.PausedCLIs)
		slices.Sort(clis)
		cliTag := strings.Join(clis, ",")
		if cliTag == "" {
			cliTag = "unknown"
		}
		add(IncidentSignal{
			Code:     "babysitter_quota_stall",
			Key:      fmt.Sprintf("babysitter_quota:%s:%s", scope, cliTag),
			Scope:    scope,
			Severity: "high",
			Summary: fmt.Sprintf("%s babysitters stalled on quota: %d/%d active (%d armed) paused on %s for up to %s",
				scopeLabel(scope), bh.QuotaPaused, bh.ActiveTotal, bh.ArmedActive, cliTag, formatStallDuration(bh.OldestPausedSec)),
			Detail: cmpStr(bh.SampleWait, "multiple babysitters paused on provider quota"),
			Next:   "wp ci doctor",
		})
		return true
	}
	if s.Problems.FleetBabysitters == nil || !evalBabysitters("fleet", *s.Problems.FleetBabysitters) {
		evalBabysitters("project", s.Problems.Babysitters)
	}

	// Acute audit failure outage (last 2 hours): prefer fleet aggregate when
	// it triggers, but still catch project-local 100% outages even when other
	// projects are healthy.
	adv := s.Reviews.Adversarial
	if adv.FleetRecentAuditsTotal > 0 && hasRecentAuditOutage(adv.FleetRecentAuditsTotal, adv.FleetRecentAuditsFailed) {
		add(IncidentSignal{
			Code:     "recent_audit_outage",
			Key:      "audit_outage:fleet",
			Scope:    "fleet",
			Severity: "high",
			Summary: fmt.Sprintf("Fleet-wide code audit outage: %d/%d recent audit(s) failed or hit usage limits in the last 2h",
				adv.FleetRecentAuditsFailed, adv.FleetRecentAuditsTotal),
			Detail: "Follow-up and review audits are failing across repositories, blocking PR merge gates.",
			Next:   "wp server problems",
		})
	} else if hasRecentAuditOutage(adv.RecentAuditsTotal, adv.RecentAuditsFailed) {
		add(IncidentSignal{
			Code:     "recent_audit_outage",
			Key:      "audit_outage:project",
			Scope:    "project",
			Severity: "high",
			Summary: fmt.Sprintf("Code audit outage: %d/%d recent audit(s) failed or hit usage limits in the last 2h",
				adv.RecentAuditsFailed, adv.RecentAuditsTotal),
			Detail: "Recent code audits are failing or hitting usage limits, blocking PR merge gates.",
			Next:   "wp audit ls",
		})
	}

	if len(signals) == 0 {
		return nil
	}

	slices.SortStableFunc(signals, func(a, b IncidentSignal) int {
		if c := strings.Compare(a.Key, b.Key); c != 0 {
			return c
		}
		return strings.Compare(a.Code, b.Code)
	})

	h := sha256.New()
	for i, sig := range signals {
		if i > 0 {
			_, _ = h.Write([]byte{'\n'})
		}
		_, _ = h.Write([]byte(sig.Key))
	}
	fp := hex.EncodeToString(h.Sum(nil))[:16]

	summaries := make([]string, 0, min(len(signals), 3))
	for i := 0; i < len(signals) && i < 3; i++ {
		summaries = append(summaries, signals[i].Summary)
	}
	summary := strings.Join(summaries, "; ")
	if len(signals) > 3 {
		summary += fmt.Sprintf(" (+%d more)", len(signals)-3)
	}

	return &IncidentAssessment{
		Triggered:   true,
		Fingerprint: fp,
		Summary:     summary,
		Signals:     signals,
	}
}

// IncidentCooldown returns the required backoff duration before re-triggering
// an unchanged incident fingerprint after streak consecutive triggers.
// Streak 1 -> baseCooldown, streak 2 -> 2x, streak 3 -> 4x, capped at 24h.
func IncidentCooldown(baseCooldown time.Duration, streak int) time.Duration {
	if baseCooldown <= 0 {
		baseCooldown = DefaultIncidentCooldownMin * time.Minute
	}
	if streak <= 1 {
		return min(baseCooldown, 24*time.Hour)
	}
	shift := min(streak-1, 4)
	d := baseCooldown << shift
	if d > 24*time.Hour || d <= 0 {
		return 24 * time.Hour
	}
	return d
}

// IncidentChecks returns the focused set of operational checks to run and
// verify during an incident-triggered review. It reuses matching enabled daily
// checks and falls back to a synthetic incident triage check if none are enabled.
func IncidentChecks(cfg Config) []CheckConfig {
	want := map[string]bool{
		"ci_backlog":                   true,
		"stuck_items":                  true,
		"alerts_and_problems":          true,
		"review_liveness_and_bypasses": true,
	}
	var out []CheckConfig
	for _, ch := range cfg.Checks {
		if ch.Cadence == CadenceDaily && ch.Enabled && want[ch.ID] {
			out = append(out, ch)
		}
	}
	if len(out) == 0 {
		out = append(out, CheckConfig{
			ID:       "incident_stall_triage",
			Title:    "Merge-line, babysitter, and audit stall triage",
			Cadence:  CadenceDaily,
			Enabled:  true,
			Builtin:  true,
			Category: "operations",
			Prompt: "Diagnose the active merge-line, babysitter, or audit stall from the incident signals and live CLI telemetry. " +
				"Identify the blocking root cause, apply safe reversible operational fixes when allowed, file/prioritize unblocking tasks if code changes are needed, and clearly report human-only blockers without bypassing merge gates.",
		})
	}
	return out
}

func hasBabysitterQuotaStall(bh BabysitterHealth) bool {
	if bh.QuotaPaused < 2 || bh.OldestPausedSec < BabysitterQuotaStallMinAgeSec {
		return false
	}
	if bh.QuotaPaused >= 3 {
		return true
	}
	return bh.ArmedActive >= 2 && bh.QuotaPaused*2 >= bh.ArmedActive
}

func hasRecentAuditOutage(total, failed int) bool {
	if total >= 3 && failed == total {
		return true
	}
	return total >= 5 && failed*100/total >= 75
}

func formatStallDuration(sec int64) string {
	if sec <= 0 {
		return "0m"
	}
	d := time.Duration(sec) * time.Second
	if d >= 24*time.Hour {
		days := d / (24 * time.Hour)
		hrs := (d % (24 * time.Hour)) / time.Hour
		return fmt.Sprintf("%dd %dh", days, hrs)
	}
	if d >= time.Hour {
		hrs := d / time.Hour
		mins := (d % time.Hour) / time.Minute
		return fmt.Sprintf("%dh %dm", hrs, mins)
	}
	mins := max(int64(1), sec/60)
	return fmt.Sprintf("%dm", mins)
}

func formatPRNumberList(prefix string, nums []int) string {
	if len(nums) == 0 {
		return ""
	}
	parts := make([]string, len(nums))
	for i, n := range nums {
		parts[i] = fmt.Sprintf("#%d", n)
	}
	return fmt.Sprintf("%s: %s", prefix, strings.Join(parts, ", "))
}

func scopeLabel(scope string) string {
	if scope == "fleet" {
		return "Fleet"
	}
	return "Project"
}
