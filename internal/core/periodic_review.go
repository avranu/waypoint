package core

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/periodicreview"
)

const (
	// EvPeriodicReview is emitted when a project's periodic review config or run changes.
	EvPeriodicReview = "periodic_review.updated"

	periodicReviewSource     = "periodic_review"
	periodicReviewVerifySrc  = "periodic_review_verify"
	periodicReviewTimeout    = 2700
	periodicReviewVerifyTime = 600

	// periodicReviewRetryAfter is how long a failed scheduled run waits before
	// the scheduler starts a fresh attempt for the same period, up to
	// periodicReviewMaxAttempts runs a period; the failed runs stay as history.
	periodicReviewRetryAfter  = time.Hour
	periodicReviewMaxAttempts = 3

	// periodicTriageTickBudget is how long one tick may wait for free triage,
	// all of its calls together; the runs it doesn't get to stay due.
	periodicTriageTickBudget = 45 * time.Second
)

// periodicReviewSchema and periodicVerifySchema are the OpenAI strict-mode
// JSON schemas used when a periodic review, or its coverage verification,
// falls back to the LLM gateway (WP-2355, WP-662). They stay package-level
// so TestModelSchemasStrict walks them, but are filled by
// loadPeriodicReviewSchemas on first use rather than at package init, which
// every wp start pays for (WP-1398). Call it before reading either.
var periodicReviewSchema, periodicVerifySchema, periodicTriageSchema map[string]any

var loadPeriodicReviewSchemas = sync.OnceFunc(func() {
	periodicReviewSchema = map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"summary", "overall_status", "check_results", "findings", "filed_items", "auto_fixes", "deterministic_graduations", "creative_observations"},
		"properties": map[string]any{
			"summary":        map[string]any{"type": "string"},
			"overall_status": map[string]any{"type": "string", "enum": []string{"healthy", "attention", "critical", "quiet"}},
			"check_results": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"required":             []string{"check_id", "status", "summary", "evidence", "finding_count"},
					"properties": map[string]any{
						"check_id":      map[string]any{"type": "string"},
						"status":        map[string]any{"type": "string", "enum": []string{"ok", "finding", "skipped", "blocked"}},
						"summary":       map[string]any{"type": "string"},
						"evidence":      map[string]any{"type": "string"},
						"finding_count": map[string]any{"type": "integer"},
					},
				},
			},
			"findings": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"required":             []string{"id", "check_id", "title", "severity", "confidence", "recurrence", "summary", "evidence", "recommended_action", "filed_key", "needs_human_decision"},
					"properties": map[string]any{
						"id":                   map[string]any{"type": "string"},
						"check_id":             map[string]any{"type": "string"},
						"title":                map[string]any{"type": "string"},
						"severity":             map[string]any{"type": "string", "enum": []string{"high", "medium", "low"}},
						"confidence":           map[string]any{"type": "string", "enum": []string{"high", "medium", "low"}},
						"recurrence":           map[string]any{"type": "string", "enum": []string{"new", "recurring", "resolved"}},
						"summary":              map[string]any{"type": "string"},
						"evidence":             map[string]any{"type": "string"},
						"recommended_action":   map[string]any{"type": "string"},
						"filed_key":            map[string]any{"type": "string"},
						"needs_human_decision": map[string]any{"type": "boolean"},
					},
				},
			},
			"filed_items": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"required":             []string{"kind", "key", "title", "reason", "check_id"},
					"properties": map[string]any{
						"kind":     map[string]any{"type": "string", "enum": []string{"task", "request", "comment"}},
						"key":      map[string]any{"type": "string"},
						"title":    map[string]any{"type": "string"},
						"reason":   map[string]any{"type": "string"},
						"check_id": map[string]any{"type": "string"},
					},
				},
			},
			"auto_fixes": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"required":             []string{"action", "target", "outcome", "detail"},
					"properties": map[string]any{
						"action":  map[string]any{"type": "string"},
						"target":  map[string]any{"type": "string"},
						"outcome": map[string]any{"type": "string", "enum": []string{"fixed", "failed", "skipped"}},
						"detail":  map[string]any{"type": "string"},
					},
				},
			},
			"deterministic_graduations": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"required":             []string{"title", "check_id", "description", "source"},
					"properties": map[string]any{
						"title":       map[string]any{"type": "string"},
						"check_id":    map[string]any{"type": "string"},
						"description": map[string]any{"type": "string"},
						"source":      map[string]any{"type": "string"},
					},
				},
			},
			"creative_observations": map[string]any{
				"type":  "array",
				"items": map[string]any{"type": "string"},
			},
		},
	}
	periodicVerifySchema = map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"summary", "checks"},
		"properties": map[string]any{
			"summary": map[string]any{"type": "string"},
			"checks": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"required":             []string{"check_id", "status", "evidence"},
					"properties": map[string]any{
						"check_id": map[string]any{"type": "string"},
						"status":   map[string]any{"type": "string", "enum": []string{"verified", "partial", "missed"}},
						"evidence": map[string]any{"type": "string"},
					},
				},
			},
		},
	}
	periodicTriageSchema = map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"escalate", "reason", "signals"},
		"properties": map[string]any{
			"escalate": map[string]any{"type": "boolean"},
			"reason":   map[string]any{"type": "string"},
			"signals": map[string]any{
				"type":  "array",
				"items": map[string]any{"type": "string"},
			},
		},
	}
})

// PeriodicReviewConfigView combines a project's periodic review configuration
// with its computed next scheduled runs and cadence heartbeats (WP-2355).
type PeriodicReviewConfigView struct {
	ProjectKey  string                            `json:"project_key"`
	OwnerUserID int64                             `json:"owner_user_id"`
	Config      periodicreview.Config             `json:"config"`
	NextRuns    map[string]*time.Time             `json:"next_runs"`
	Heartbeat   []periodicreview.CadenceHeartbeat `json:"heartbeat"`
	UpdatedAt   *time.Time                        `json:"updated_at,omitempty"`
}

// PeriodicReviewRun is the full state of one periodic review execution.
type PeriodicReviewRun struct {
	ID               int64                              `json:"id"`
	ProjectKey       string                             `json:"project_key"`
	Cadence          string                             `json:"cadence"`
	PeriodKey        string                             `json:"period_key"`
	TriggerKind      string                             `json:"trigger_kind"`
	Status           string                             `json:"status"`
	Model            string                             `json:"model,omitempty"`
	RunnerJobID      *int64                             `json:"runner_job_id,omitempty"`
	VerifyJobID      *int64                             `json:"verify_job_id,omitempty"`
	PageID           *int64                             `json:"page_id,omitempty"`
	PageCode         string                             `json:"page_code,omitempty"`
	Snapshot         *periodicreview.Snapshot           `json:"snapshot,omitempty"`
	Delta            *periodicreview.Delta              `json:"delta,omitempty"`
	Report           *periodicreview.ReviewReport       `json:"report,omitempty"`
	ReportText       string                             `json:"report_text,omitempty"`
	ReportWithheld   bool                               `json:"report_withheld,omitempty"` // written from server-wide telemetry this viewer can't see
	Verification     *periodicreview.VerificationReport `json:"verification,omitempty"`
	FindingsCount    int                                `json:"findings_count"`
	FiledIssues      []periodicreview.FiledItem         `json:"filed_issues"`
	FiledRequests    []periodicreview.FiledItem         `json:"filed_requests"`
	CoverageVerified *bool                              `json:"coverage_verified,omitempty"`
	Error            string                             `json:"error,omitempty"`
	StartedAt        time.Time                          `json:"started_at"`
	FinishedAt       *time.Time                         `json:"finished_at,omitempty"`
}

// PeriodicReviewRunSummary is the lightweight list representation of a run.
type PeriodicReviewRunSummary struct {
	ID               int64                      `json:"id"`
	ProjectKey       string                     `json:"project_key"`
	Cadence          string                     `json:"cadence"`
	PeriodKey        string                     `json:"period_key"`
	TriggerKind      string                     `json:"trigger_kind"`
	Status           string                     `json:"status"`
	Model            string                     `json:"model,omitempty"`
	PageID           *int64                     `json:"page_id,omitempty"`
	PageCode         string                     `json:"page_code,omitempty"`
	FindingsCount    int                        `json:"findings_count"`
	FiledIssues      []periodicreview.FiledItem `json:"filed_issues"`
	FiledRequests    []periodicreview.FiledItem `json:"filed_requests"`
	CoverageVerified *bool                      `json:"coverage_verified,omitempty"`
	CoveragePct      *float64                   `json:"coverage_pct,omitempty"`
	CoverageChecked  int                        `json:"coverage_checked,omitempty"`
	CoverageTotal    int                        `json:"coverage_total,omitempty"`
	Summary          string                     `json:"summary,omitempty"`
	ReportWithheld   bool                       `json:"report_withheld,omitempty"` // as PeriodicReviewRun's
	Error            string                     `json:"error,omitempty"`
	StartedAt        time.Time                  `json:"started_at"`
	FinishedAt       *time.Time                 `json:"finished_at,omitempty"`
}

// periodicRunRecord is a stored run as Waypoint itself uses it. What a caller
// gets of it is built by toPublic and toSummary.
type periodicRunRecord struct {
	ID                int64
	ProjectID         int64
	OwnerUserID       int64
	ProjectKey        string
	Cadence           string
	PeriodKey         string
	TriggerKind       string
	Status            string
	Model             string
	RunnerJobID       *int64
	VerifyJobID       *int64
	PageID            *int64
	PageCode          string
	ServerWide        bool // collected with admin-only telemetry: decides its token and its readers
	SnapshotJSON      string
	DeltasJSON        string
	ReportJSON        string
	ReportText        string
	VerificationJSON  string
	FindingsCount     int
	FiledIssuesJSON   string
	FiledRequestsJSON string
	CoverageVerified  *bool
	Error             string
	StartedAt         time.Time
	FinishedAt        *time.Time
}

// GetPeriodicReviewConfig returns a project's periodic review configuration
// (merged with defaults), next scheduled times, and cadence heartbeats.
func (s *Service) GetPeriodicReviewConfig(ctx context.Context, actor *Actor, projectRef string) (*PeriodicReviewConfigView, error) {
	p, err := s.projectByRef(ctx, s.db.R, projectRef)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectRole(ctx, s.db.R, actor, p.ID, RoleViewer); err != nil {
		return nil, err
	}
	cfg, ownerID, updatedAt, _, err := s.loadPeriodicReviewConfig(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	now := s.now()
	nextRuns := map[string]*time.Time{
		periodicreview.CadenceDaily:   nil,
		periodicreview.CadenceWeekly:  nil,
		periodicreview.CadenceMonthly: nil,
	}
	if cfg.Enabled {
		for _, cad := range []string{periodicreview.CadenceDaily, periodicreview.CadenceWeekly, periodicreview.CadenceMonthly} {
			if next := periodicreview.NextScheduledAt(cad, cfg.ScheduleFor(cad), cfg.TimeZone, now); !next.IsZero() {
				t := next
				nextRuns[cad] = &t
			}
		}
	}
	hb, err := s.collectPeriodicHeartbeats(ctx, p.ID, cfg, now)
	if err != nil {
		return nil, err
	}
	return &PeriodicReviewConfigView{
		ProjectKey:  p.Key,
		OwnerUserID: ownerID,
		Config:      cfg,
		NextRuns:    nextRuns,
		Heartbeat:   hb,
		UpdatedAt:   updatedAt,
	}, nil
}

// UpdatePeriodicReviewConfig validates and persists a project's periodic review
// configuration. Requires RoleOwner and write access.
func (s *Service) UpdatePeriodicReviewConfig(ctx context.Context, actor *Actor, projectRef string, cfg periodicreview.Config) (*PeriodicReviewConfigView, error) {
	if err := actor.CanWrite(); err != nil {
		return nil, err
	}
	p, err := s.projectByRef(ctx, s.db.R, projectRef)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectRole(ctx, s.db.R, actor, p.ID, RoleOwner); err != nil {
		return nil, err
	}
	norm, err := periodicreview.NormalizeConfig(cfg)
	if err != nil {
		return nil, invalid("%v", err)
	}
	if norm.Repo != "" && !validCloneURL(norm.Repo) {
		repos, rerr := s.projectRepoList(ctx, p.ID)
		if rerr != nil {
			return nil, rerr
		}
		matched := false
		for _, r := range repos {
			if strings.EqualFold(r.Repo, norm.Repo) {
				matched = true
				break
			}
		}
		if !matched {
			return nil, invalid("repo %q must be a clone URL or a repository attached to %s", norm.Repo, p.Key)
		}
	}

	if !actor.IsAdmin() || actor.IsAgent() {
		cur, _, _, _, loadErr := s.loadPeriodicReviewConfig(ctx, p.ID)
		if loadErr != nil {
			return nil, loadErr
		}
		if norm.AllowServerWideAutoFile && !cur.AllowServerWideAutoFile {
			return nil, fmt.Errorf("only an instance admin, not an agent, can let reviews that read server-wide telemetry file items in the project: %w", ErrForbidden)
		}
		// Only a human instance admin may toggle AllowServerWideAutoFile; a
		// non-admin owner or agent saving other settings (or omitting the
		// omitempty field) preserves the admin's setting rather than silently
		// wiping it.
		if !norm.AllowServerWideAutoFile && cur.AllowServerWideAutoFile {
			norm.AllowServerWideAutoFile = true
		}
	}

	// Like an automation, the review runs on the runners of whoever last saved
	// it: the saver's prompts and repo never run on someone else's machine.
	// An agent names nobody, so its saves leave the review gateway-only until a
	// person saves it again.
	var owner any
	switch {
	case actor.IsAgent():
	case actor.ID() != 0:
		owner = actor.ID()
	default:
		_, existingOwner, _, _, loadErr := s.loadPeriodicReviewConfig(ctx, p.ID)
		if loadErr != nil {
			return nil, loadErr
		}
		owner = nullUser(existingOwner)
	}

	raw, err := json.Marshal(norm)
	if err != nil {
		return nil, err
	}
	nowMS := s.nowMS()
	err = s.write(ctx, actor, func(t *tx) error {
		if _, err := t.ExecContext(ctx, `
			INSERT INTO periodic_review_configs(project_id, owner_user_id, config_json, updated_at)
			VALUES (?, ?, ?, ?)
			ON CONFLICT(project_id) DO UPDATE SET
				owner_user_id = excluded.owner_user_id,
				config_json = excluded.config_json,
				updated_at = excluded.updated_at`,
			p.ID, owner, string(raw), nowMS,
		); err != nil {
			return err
		}
		t.emit(&Event{Kind: EvPeriodicReview, ProjectID: p.ID, Field: "config"})
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.audit(ctx, actor, AuditEntry{
		Action:     "periodic_review.config",
		Category:   AuditSettings,
		TargetType: "project",
		TargetID:   p.ID,
		Target:     p.Key,
		Detail:     "updated periodic review configuration",
	})
	return s.GetPeriodicReviewConfig(ctx, actor, p.Key)
}

// TriggerPeriodicReview starts an immediate manual periodic review run for the
// given project and cadence. Requires RoleEditor and write access.
func (s *Service) TriggerPeriodicReview(ctx context.Context, actor *Actor, projectRef, cadence string) (*PeriodicReviewRun, error) {
	if err := actor.CanWrite(); err != nil {
		return nil, err
	}
	cadence = strings.ToLower(strings.TrimSpace(cadence))
	if !periodicreview.ValidCadence(cadence) {
		return nil, invalid("cadence must be daily, weekly, or monthly")
	}
	p, err := s.projectByRef(ctx, s.db.R, projectRef)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectRole(ctx, s.db.R, actor, p.ID, RoleEditor); err != nil {
		return nil, err
	}

	cfg, storedOwnerID, _, _, err := s.loadPeriodicReviewConfig(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	ownerID, err := s.resolvePeriodicReviewOwner(ctx, p.ID, storedOwnerID)
	if err != nil {
		return nil, err
	}
	if ownerID == 0 && actor.IsAdmin() && !actor.IsAgent() {
		// Nobody who saved it can lend runners: an admin's own trigger runs on their own.
		ownerID = actor.ID()
	}
	if ownerID == 0 && s.LLM == nil {
		return nil, invalid("%s's health review has no runners to use (an owner must save its settings) and no LLM gateway is set up", p.Key)
	}

	includeServerWide := false
	if actor.IsAdmin() {
		onlyAdmins, memErr := s.projectHasOnlyAdmins(ctx, p.ID)
		if memErr != nil {
			s.log.WarnContext(ctx, "check periodic review project non-admin members", "project", p.Key, "err", memErr)
		} else {
			includeServerWide = onlyAdmins
		}
	}
	snap := s.collectHealthSnapshot(ctx, p.ID, p.Key, periodicWindowDays(cadence), includeServerWide)
	snap.Cadence = cadence
	prev := s.latestPeriodicSnapshot(ctx, p.ID, cadence, includeServerWide)
	delta := periodicreview.ComputeDelta(prev, snap)

	snapBytes, err := json.Marshal(snap)
	if err != nil {
		return nil, err
	}
	deltaBytes, err := json.Marshal(delta)
	if err != nil {
		return nil, err
	}

	nowMS := s.nowMS()
	var runID int64
	err = s.write(ctx, actor, func(t *tx) error {
		var active int
		if checkErr := t.QueryRowContext(ctx, `
			SELECT count(*) FROM periodic_review_runs
			WHERE project_id = ? AND cadence = ? AND status IN (?, ?, ?)`,
			p.ID, cadence, periodicreview.StatusQueued, periodicreview.StatusRunning, periodicreview.StatusVerifying,
		).Scan(&active); checkErr != nil {
			return checkErr
		}
		if active > 0 {
			return invalid("a %s periodic review run is already in progress for %s", cadence, p.Key)
		}
		periodKey, keyErr := nextManualPeriodKey(ctx, t, p.ID, cadence, nowMS)
		if keyErr != nil {
			return keyErr
		}
		var runOwner any
		if ownerID > 0 {
			runOwner = ownerID
		}
		res, execErr := t.ExecContext(ctx, `
			INSERT INTO periodic_review_runs(
				project_id, owner_user_id, cadence, period_key, trigger_kind, status,
				server_wide, snapshot_json, deltas_json, started_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			p.ID, runOwner, cadence, periodKey, periodicreview.TriggerManual, periodicreview.StatusQueued,
			boolInt(snap.ServerWide), string(snapBytes), string(deltaBytes), nowMS,
		)
		if execErr != nil {
			return execErr
		}
		runID, _ = res.LastInsertId()
		if snap.Incident != nil && snap.Incident.Triggered && snap.Incident.Fingerprint != "" {
			if err := upsertPeriodicIncidentTriggered(ctx, t, p.ID, snap.Incident.Fingerprint, nowMS, false); err != nil {
				return err
			}
		}
		t.emit(&Event{Kind: EvPeriodicReview, ProjectID: p.ID, Field: "run", New: periodicreview.StatusQueued})
		return nil
	})
	if err != nil {
		return nil, err
	}

	rec, err := s.periodicRunRow(ctx, runID)
	if err != nil {
		return nil, err // it stays queued: the next CheckPeriodicReviews dispatches it
	}
	s.dispatchPeriodicReviewRun(ctx, rec, p, cfg, ownerID, false)
	return s.GetPeriodicReviewRun(ctx, actor, runID)
}

// ListPeriodicReviewRuns lists recent periodic review runs for a project.
func (s *Service) ListPeriodicReviewRuns(ctx context.Context, actor *Actor, projectRef, cadence string, limit int) ([]PeriodicReviewRunSummary, error) {
	p, err := s.projectByRef(ctx, s.db.R, projectRef)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectRole(ctx, s.db.R, actor, p.ID, RoleViewer); err != nil {
		return nil, err
	}
	cadence = strings.ToLower(strings.TrimSpace(cadence))
	if cadence != "" && !periodicreview.ValidCadence(cadence) {
		return nil, invalid("cadence must be daily, weekly, or monthly")
	}
	if limit <= 0 {
		limit = 20
	}
	limit = min(limit, 200)

	args := []any{p.ID}
	where := `r.project_id = ?`
	if cadence != "" {
		where += ` AND r.cadence = ?`
		args = append(args, cadence)
	}
	args = append(args, limit)

	// #nosec G202 -- where is built from fixed conditions; values are bound
	rows, err := s.db.R.QueryContext(ctx, periodicRunSelect(false)+`
		WHERE `+where+`
		ORDER BY r.started_at DESC, r.id DESC
		LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := []PeriodicReviewRunSummary{}
	for rows.Next() {
		rec, err := scanPeriodicRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec.toSummary(actor))
	}
	return out, rows.Err()
}

// GetPeriodicReviewRun returns the full details of a single periodic review run.
func (s *Service) GetPeriodicReviewRun(ctx context.Context, actor *Actor, runID int64) (*PeriodicReviewRun, error) {
	rec, err := s.periodicRunRow(ctx, runID)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectRole(ctx, s.db.R, actor, rec.ProjectID, RoleViewer); err != nil {
		return nil, err
	}
	return rec.toPublic(actor), nil
}

// CancelPeriodicReviewRun cancels an active periodic review run and any
// underlying runner/verification job. Requires RoleEditor and write access.
func (s *Service) CancelPeriodicReviewRun(ctx context.Context, actor *Actor, runID int64) (*PeriodicReviewRun, error) {
	if err := actor.CanWrite(); err != nil {
		return nil, err
	}
	rec, err := s.periodicRunRow(ctx, runID)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectRole(ctx, s.db.R, actor, rec.ProjectID, RoleEditor); err != nil {
		return nil, err
	}
	if isPeriodicRunTerminal(rec.Status) {
		return rec.toPublic(actor), nil
	}
	nowMS := s.nowMS()
	// The run and its jobs end in one write, so a cancel that fails leaves both
	// going. The jobs are those it has now, not those rec was read with.
	err = s.write(ctx, actor, func(t *tx) error {
		var reviewJob, verifyJob sql.NullInt64
		err := t.QueryRowContext(ctx, `
			UPDATE periodic_review_runs
			SET status = ?, error = ?, finished_at = ?
			WHERE id = ? AND status NOT IN (?, ?, ?, ?)
			RETURNING runner_job_id, verify_job_id`,
			periodicreview.StatusCancelled, "cancelled by user", nowMS,
			runID, periodicreview.StatusDone, periodicreview.StatusQuiet, periodicreview.StatusFailed, periodicreview.StatusCancelled,
		).Scan(&reviewJob, &verifyJob)
		if errors.Is(err, sql.ErrNoRows) {
			return nil // it ended meanwhile
		}
		if err != nil {
			return err
		}
		for _, job := range []sql.NullInt64{reviewJob, verifyJob} {
			if !job.Valid {
				continue
			}
			if err := t.finishRunnerJob(ctx, job.Int64, "cancelled", nil, nil, "periodic review cancelled"); err != nil {
				return err
			}
		}
		t.emit(&Event{Kind: EvPeriodicReview, ProjectID: rec.ProjectID, Field: "run", New: periodicreview.StatusCancelled})
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.kickRunners()
	return s.GetPeriodicReviewRun(ctx, actor, runID)
}

// CheckPeriodicReviews is the scheduled background tick that:
//  1. Recovers stale/orphaned queued, running, or verifying runs.
//  2. Polls running primary reviewer jobs and advances completed ones to Page creation + coverage verification.
//  3. Polls verifying jobs and finalizes runs with coverage metrics and notifications.
//  4. Queues due daily/weekly/monthly reviews (or records quiet runs when wake_only_on_change is enabled and clean).
//  5. Runs cheap deterministic stall probes to trigger out-of-band incident reviews (WP-2568).
//  6. Dispatches queued runs: scheduled, incident, and manual ones TriggerPeriodicReview left for the gateway.
//  7. Asks a free model about the clean runs that want it (triage_on_quiet), then records each as quiet or wakes a reviewer.
//
// Runs already under way come first, and triage last: 6 and 7 may wait on the
// LLM gateway, and nothing else in the tick should wait for optional triage.
func (s *Service) CheckPeriodicReviews(ctx context.Context) {
	s.recoverStalePeriodicRuns(ctx)
	s.pollRunningPeriodicReviews(ctx)
	s.pollVerifyingPeriodicReviews(ctx)
	due := s.triggerDuePeriodicReviews(ctx)
	s.triggerIncidentPeriodicReviews(ctx)
	s.dispatchQueuedPeriodicReviews(ctx)
	if s.triageQuietReviews(ctx, due, periodicTriageTickBudget) {
		s.dispatchQueuedPeriodicReviews(ctx)
	}
}

func (s *Service) recoverStalePeriodicRuns(ctx context.Context) {
	nowMS := s.nowMS()
	queuedCutoff := nowMS - (10 * time.Minute).Milliseconds()
	activeCutoff := nowMS - (15 * time.Minute).Milliseconds()

	// 1. Queued runs older than 10m -> mark failed.
	queuedIDs, err := queryIDs(ctx, s.db.R, `
		SELECT id FROM periodic_review_runs
		WHERE status = ? AND started_at < ?
		ORDER BY started_at ASC`,
		periodicreview.StatusQueued, queuedCutoff,
	)
	if err != nil {
		s.log.WarnContext(ctx, "list stale queued periodic reviews", "err", err)
	} else {
		for _, id := range queuedIDs {
			if ctx.Err() != nil {
				return
			}
			rec, recErr := s.periodicRunRow(ctx, id)
			if recErr != nil || rec.Status != periodicreview.StatusQueued {
				continue
			}
			ownerID, ownerErr := s.periodicRunOwner(ctx, rec.ProjectID)
			if ownerErr != nil {
				s.log.WarnContext(ctx, "resolve owner for stale queued periodic review", "run", rec.ID, "project", rec.ProjectKey, "err", ownerErr)
			}
			s.failPeriodicReviewRun(ctx, rec, ownerID, "queued review run timed out before dispatch")
		}
	}

	// 2. Running runs with runner_job_id IS NULL older than 15m -> mark failed.
	runningIDs, err := queryIDs(ctx, s.db.R, `
		SELECT id FROM periodic_review_runs
		WHERE status = ? AND runner_job_id IS NULL AND started_at < ?
		ORDER BY started_at ASC`,
		periodicreview.StatusRunning, activeCutoff,
	)
	if err != nil {
		s.log.WarnContext(ctx, "list stale running periodic reviews", "err", err)
	} else {
		for _, id := range runningIDs {
			if ctx.Err() != nil {
				return
			}
			rec, recErr := s.periodicRunRow(ctx, id)
			if recErr != nil || rec.Status != periodicreview.StatusRunning || rec.RunnerJobID != nil {
				continue
			}
			ownerID, ownerErr := s.periodicRunOwner(ctx, rec.ProjectID)
			if ownerErr != nil {
				s.log.WarnContext(ctx, "resolve owner for stale running periodic review", "run", rec.ID, "project", rec.ProjectKey, "err", ownerErr)
			}
			s.failPeriodicReviewRun(ctx, rec, ownerID, "review job was lost or timed out")
		}
	}

	// 3. Verifying runs with verify_job_id IS NULL older than 15m -> finalize as done with coverage_verified = false.
	verifyingIDs, err := queryIDs(ctx, s.db.R, `
		SELECT id FROM periodic_review_runs
		WHERE status = ? AND verify_job_id IS NULL AND started_at < ?
		ORDER BY started_at ASC`,
		periodicreview.StatusVerifying, activeCutoff,
	)
	if err != nil {
		s.log.WarnContext(ctx, "list stale verifying periodic reviews", "err", err)
	} else {
		for _, id := range verifyingIDs {
			if ctx.Err() != nil {
				return
			}
			rec, recErr := s.periodicRunRow(ctx, id)
			if recErr != nil || rec.Status != periodicreview.StatusVerifying || rec.VerifyJobID != nil {
				continue
			}
			ownerID, ownerErr := s.periodicRunOwner(ctx, rec.ProjectID)
			if ownerErr != nil {
				s.log.WarnContext(ctx, "resolve owner for stale verifying periodic review", "run", rec.ID, "project", rec.ProjectKey, "err", ownerErr)
			}
			s.finishVerification(ctx, rec, ownerID, nil, "", nil, errors.New("verification job was lost or timed out"))
		}
	}
}

func (s *Service) dispatchQueuedPeriodicReviews(ctx context.Context) {
	ids, err := queryIDs(ctx, s.db.R, `
		SELECT id FROM periodic_review_runs
		WHERE status = ?
		ORDER BY started_at ASC`,
		periodicreview.StatusQueued,
	)
	if err != nil {
		s.log.WarnContext(ctx, "list queued periodic reviews", "err", err)
		return
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		rec, recErr := s.periodicRunRow(ctx, id)
		if recErr != nil || rec.Status != periodicreview.StatusQueued {
			continue
		}
		p, pErr := s.projectByID(ctx, s.db.R, rec.ProjectID)
		if pErr != nil {
			s.log.WarnContext(ctx, "load project for queued periodic review", "run", id, "err", pErr)
			continue
		}
		cfg, storedOwnerID, _, _, cfgErr := s.loadPeriodicReviewConfig(ctx, rec.ProjectID)
		if cfgErr != nil {
			s.log.WarnContext(ctx, "load config for queued periodic review", "run", id, "err", cfgErr)
			continue
		}
		ownerID, ownerErr := s.pinnedPeriodicRunOwner(ctx, rec, storedOwnerID)
		if ownerErr != nil {
			s.failPeriodicReviewRun(ctx, rec, 0, ownerErr.Error())
			continue
		}
		s.dispatchPeriodicReviewRun(ctx, rec, p, cfg, ownerID, true)
	}
}

// dueReview is a scheduled run that is due but not stored yet.
type dueReview struct {
	project   *Project
	ownerID   int64
	cadence   string
	periodKey string
	attempt   int
	startedMS int64
	snap      periodicreview.Snapshot
	delta     periodicreview.Delta
}

// triggerDuePeriodicReviews stores each due run as queued, or as quiet when
// its snapshot is clean and nothing else is to look at it. It returns the clean
// ones that want a free model's look first (triageQuietReviews), not stored.
func (s *Service) triggerDuePeriodicReviews(ctx context.Context) (triage []dueReview) {
	type cfgRow struct {
		projectID int64
		ownerID   int64
		raw       string
	}
	rows, err := s.db.R.QueryContext(ctx, `
		SELECT c.project_id, coalesce(c.owner_user_id, 0), c.config_json
		FROM periodic_review_configs c
		JOIN projects p ON p.id = c.project_id
		WHERE p.archived = 0
		ORDER BY c.project_id`)
	if err != nil {
		s.log.WarnContext(ctx, "list periodic review configs", "err", err)
		return nil
	}
	var list []cfgRow
	for rows.Next() {
		var r cfgRow
		if scanErr := rows.Scan(&r.projectID, &r.ownerID, &r.raw); scanErr != nil {
			s.log.WarnContext(ctx, "scan periodic review config", "err", scanErr)
			break
		}
		list = append(list, r)
	}
	if err := rows.Err(); err != nil {
		s.log.WarnContext(ctx, "iterate periodic review configs", "err", err)
	}
	_ = rows.Close()

	now := s.now()
	nowMS := now.UnixMilli()
	cadences := []string{periodicreview.CadenceDaily, periodicreview.CadenceWeekly, periodicreview.CadenceMonthly}

	for _, r := range list {
		if ctx.Err() != nil {
			return triage
		}
		rawCfg := periodicreview.Config{IncidentTrigger: periodicreview.DefaultIncidentTriggerConfig()}
		if err := json.Unmarshal([]byte(r.raw), &rawCfg); err != nil {
			s.log.WarnContext(ctx, "parse periodic review config", "project_id", r.projectID, "err", err)
			continue
		}
		cfg, err := periodicreview.NormalizeConfig(rawCfg)
		if err != nil {
			s.log.WarnContext(ctx, "normalize periodic review config", "project_id", r.projectID, "err", err)
			continue
		}
		if !cfg.Enabled {
			continue
		}
		p, err := s.projectByID(ctx, s.db.R, r.projectID)
		if err != nil {
			s.log.WarnContext(ctx, "load project for periodic review", "project_id", r.projectID, "err", err)
			continue
		}
		ownerID, ownerErr := s.resolvePeriodicReviewOwner(ctx, p.ID, r.ownerID)
		if ownerErr != nil {
			s.log.WarnContext(ctx, "skipping scheduled periodic review: resolve owner", "project", p.Key, "stored_owner_id", r.ownerID, "err", ownerErr)
			continue
		}
		ownerIsAdmin, admErr := s.userIsAdmin(ctx, ownerID)
		if admErr != nil {
			s.log.WarnContext(ctx, "check periodic review owner admin role", "project", p.Key, "owner_id", ownerID, "err", admErr)
			ownerIsAdmin = false
		}
		includeServerWide := false
		if ownerIsAdmin {
			onlyAdmins, memErr := s.projectHasOnlyAdmins(ctx, p.ID)
			if memErr != nil {
				s.log.WarnContext(ctx, "check periodic review project non-admin members", "project", p.Key, "err", memErr)
			} else {
				includeServerWide = onlyAdmins
			}
		}

		// Don't start a concurrent scheduled run while an incident periodic
		// review is already active on this project; it will queue on the next
		// tick once the incident run finishes.
		var activeIncident int
		if err := s.db.R.QueryRowContext(ctx, `
			SELECT count(*) FROM periodic_review_runs
			WHERE project_id = ? AND trigger_kind = ? AND status IN (?, ?, ?)`,
			p.ID, periodicreview.TriggerIncident,
			periodicreview.StatusQueued, periodicreview.StatusRunning, periodicreview.StatusVerifying,
		).Scan(&activeIncident); err != nil {
			s.log.WarnContext(ctx, "check active incident periodic reviews before scheduled trigger", "project", p.Key, "err", err)
			continue
		}
		if activeIncident > 0 {
			continue
		}

		for _, cad := range cadences {
			sched := cfg.ScheduleFor(cad)
			periodKey, due := periodicreview.DuePeriodKey(cad, sched, cfg.TimeZone, now)
			if !due {
				continue
			}
			attempt, ok, err := s.nextScheduledAttempt(ctx, p.ID, cad, periodKey, nowMS)
			if err != nil {
				s.log.WarnContext(ctx, "check periodic review run existence", "project", p.Key, "cadence", cad, "err", err)
				continue
			}
			if !ok {
				continue
			}

			snap := s.collectHealthSnapshot(ctx, p.ID, p.Key, periodicWindowDays(cad), includeServerWide)
			snap.Cadence = cad
			prev := s.latestPeriodicSnapshot(ctx, p.ID, cad, includeServerWide)
			delta := periodicreview.ComputeDelta(prev, snap)

			d := dueReview{
				project: p, ownerID: ownerID, cadence: cad, periodKey: periodKey, attempt: attempt,
				startedMS: nowMS, snap: snap, delta: delta,
			}
			// Deterministic-first quiet-run gate: when healthy (no anomalies, no
			// significant delta, no collector errors), burn zero paid LLM quota.
			clean := sched.WakeOnlyOnChange && !delta.HasSignificantChange && len(snap.Anomalies) == 0 && len(snap.Errors) == 0
			switch {
			case !clean:
				s.storeScheduledReview(ctx, d, nil, "")
			case sched.TriageOnQuiet:
				triage = append(triage, d)
			default:
				s.storeScheduledReview(ctx, d, &periodicreview.ReviewReport{
					Summary: "Quiet run: no anomalies or significant deltas detected.",
				}, "")
			}
		}
	}
	return triage
}

// triageQuietReviews asks a free model about each clean run in due, for subtle
// anomalies the checks don't cover, and stores it as quiet or, when the model
// escalates, as queued; it reports whether it queued any. All the calls share
// one deadline, budget from now. A run it has no time for, or whose call that
// deadline cut short, isn't stored, so it is due again at the next tick. The
// first call had the whole budget, so it is stored whatever came of it: a stuck
// gateway still settles one run a tick.
func (s *Service) triageQuietReviews(ctx context.Context, due []dueReview, budget time.Duration) (queued bool) {
	tctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	for i, d := range due {
		tRes := quietTriageResult{}
		if i == 0 || tctx.Err() == nil {
			tRes = s.runQuietTriage(tctx, d.project.Key, d.cadence, d.snap, d.delta)
		}
		if ctx.Err() != nil {
			return queued // shutting down: nothing was decided
		}
		if i > 0 && !tRes.answered && tctx.Err() != nil {
			s.log.InfoContext(ctx, "free triage ran out of time; the other due periodic reviews wait for the next tick", "left", len(due)-i)
			return queued
		}
		// Kept with the snapshot whatever it decided, so how often triage
		// runs and wakes a reviewer can be counted even when that review
		// never finishes (4832.4).
		d.snap.Triage = &periodicreview.CheckResult{
			CheckID: "quiet_triage", Status: tRes.status, Summary: tRes.summary, Evidence: tRes.model,
		}
		if tRes.escalate {
			d.snap.Anomalies = append(d.snap.Anomalies, periodicreview.Anomaly{
				Code:     "cheap_triage_escalation",
				Category: "operations",
				Severity: "medium",
				Summary:  excerpt(strings.TrimSpace(tRes.reason), 240),
				Value:    strings.Join(tRes.signals, ","),
			})
			s.storeScheduledReview(ctx, d, nil, "")
			queued = true
			continue
		}
		s.storeScheduledReview(ctx, d, &periodicreview.ReviewReport{
			Summary:      fmt.Sprintf("Quiet run: no anomalies or significant deltas detected (%s).", tRes.summary),
			CheckResults: []periodicreview.CheckResult{*d.snap.Triage},
		}, tRes.model)
	}
	return queued
}

// storeScheduledReview inserts the due run d: finished and quiet with the
// report quiet, made by model, or, when quiet is nil, queued for
// dispatchQueuedPeriodicReviews.
func (s *Service) storeScheduledReview(ctx context.Context, d dueReview, quiet *periodicreview.ReviewReport, model string) {
	p, cad := d.project, d.cadence
	status, rep, reportText := periodicreview.StatusQueued, []byte("{}"), ""
	var finishedAt any
	var err error
	if quiet != nil {
		quiet.OverallStatus = periodicreview.StatusQuiet
		status, reportText, finishedAt = periodicreview.StatusQuiet, quiet.Summary, d.startedMS
		if rep, err = json.Marshal(quiet); err != nil {
			s.log.WarnContext(ctx, "marshal quiet periodic review report", "project", p.Key, "err", err)
			return
		}
	}
	snapBytes, err := json.Marshal(d.snap)
	if err != nil {
		s.log.WarnContext(ctx, "marshal periodic review snapshot", "project", p.Key, "err", err)
		return
	}
	deltaBytes, err := json.Marshal(d.delta)
	if err != nil {
		s.log.WarnContext(ctx, "marshal periodic review delta", "project", p.Key, "err", err)
		return
	}
	var runOwner any
	if d.ownerID > 0 {
		runOwner = d.ownerID
	}
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		res, execErr := t.ExecContext(ctx, `
			INSERT INTO periodic_review_runs(
				project_id, owner_user_id, cadence, period_key, attempt, trigger_kind, status, model,
				server_wide, snapshot_json, deltas_json, report_json, report_text,
				started_at, finished_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(project_id, cadence, period_key, attempt) DO NOTHING`,
			p.ID, runOwner, cad, d.periodKey, d.attempt, periodicreview.TriggerScheduled, status, model,
			boolInt(d.snap.ServerWide), string(snapBytes), string(deltaBytes), string(rep), reportText,
			d.startedMS, finishedAt,
		)
		if execErr != nil {
			return execErr
		}
		if n, _ := res.RowsAffected(); n > 0 {
			if quiet == nil && d.snap.Incident != nil && d.snap.Incident.Triggered && d.snap.Incident.Fingerprint != "" {
				if err := upsertPeriodicIncidentTriggered(ctx, t, p.ID, d.snap.Incident.Fingerprint, d.startedMS, false); err != nil {
					return err
				}
			}
			t.emit(&Event{Kind: EvPeriodicReview, ProjectID: p.ID, Field: "run", New: status})
		}
		return nil
	}); err != nil {
		s.log.WarnContext(ctx, "insert scheduled periodic review run", "project", p.Key, "cadence", cad, "err", err)
	}
}

// nextScheduledAttempt is the attempt number a scheduled run for periodKey
// would take, and whether one is due: not while any run for the key is still
// going or succeeded, not within periodicReviewRetryAfter of the last failed
// attempt, and not once periodicReviewMaxAttempts have failed. A failed run
// stays as history; the next attempt is a new row, which the unique
// (period_key, attempt) keeps to one when two ticks race.
func (s *Service) nextScheduledAttempt(ctx context.Context, projectID int64, cadence, periodKey string, nowMS int64) (int, bool, error) {
	var attempts, unfailed int
	var lastStarted int64
	if err := s.db.R.QueryRowContext(ctx, `
		SELECT coalesce(max(attempt), 0),
			coalesce(sum(CASE WHEN status = ? THEN 0 ELSE 1 END), 0),
			coalesce(max(started_at), 0)
		FROM periodic_review_runs
		WHERE project_id = ? AND cadence = ? AND period_key = ?`,
		periodicreview.StatusFailed, projectID, cadence, periodKey,
	).Scan(&attempts, &unfailed, &lastStarted); err != nil {
		return 0, false, err
	}
	switch {
	case attempts == 0:
		return 1, true, nil
	case unfailed > 0, attempts >= periodicReviewMaxAttempts,
		lastStarted > nowMS-periodicReviewRetryAfter.Milliseconds():
		return 0, false, nil
	}
	return attempts + 1, true, nil
}

// dispatchPeriodicReviewRun starts the queued run rec, from what is stored of
// it: the first dispatch and a fallback (tryFallbackPeriodicModel) read the
// same record, so they can't disagree about its snapshot or its token.
func (s *Service) dispatchPeriodicReviewRun(
	ctx context.Context,
	rec *periodicRunRecord,
	p *Project,
	cfg periodicreview.Config,
	ownerID int64,
	allowSyncGateway bool,
) {
	runID, cadence := rec.ID, rec.Cadence
	snap, delta, err := rec.reviewInputs()
	if err != nil {
		s.failPeriodicReviewRun(ctx, rec, ownerID, err.Error())
		return
	}
	now := s.now()
	chain := s.periodicPrimaryChain(ctx, ownerID, p.ID, cfg, now)

	repoURL := s.periodicReviewRepoURL(ctx, p.ID, cfg.Repo)
	prompt, gwPrompt := buildPeriodicPrompts(rec, p, cfg, snap, delta)
	tokenReadOnly := cfg.ServerWideReadOnly(rec.ServerWide)

	var lastErr error
	if repoURL != "" && ownerID != 0 {
		// Dispatch to the first non-quota-blocked model in the chain with an online runner.
		for _, m := range chain {
			if s.periodicModelQuotaBlocked(ctx, ownerID, p.ID, m, now) {
				s.log.InfoContext(ctx, "skipping quota-blocked periodic review model", "project", p.Key, "run", runID, "model", m.Label())
				continue
			}
			inBytes, err := marshalPeriodicAgentJob(m, prompt, repoURL, periodicreview.ReviewReportSchema, AgentEditRun, tokenReadOnly, rec.ServerWide)
			if err != nil {
				lastErr = err
				continue
			}
			if !s.hasOnlineRunner(ctx, ownerID, JobAgent, inBytes) {
				continue
			}
			job, err := s.EnqueueRunnerJob(ctx, SystemActor(), RunnerJobInput{
				Kind:      JobAgent,
				OwnerID:   ownerID,
				ProjectID: p.ID,
				Source:    periodicReviewSource,
				SourceID:  runID,
				Timeout:   periodicReviewTimeout,
				Input:     inBytes,
			})
			if err != nil {
				lastErr = err
				continue
			}
			if !s.markPeriodicRunRunning(ctx, runID, p.ID, m.Label(), job.ID, true) {
				s.cancelStepJob(ctx, job.ID, "periodic review already finalized or cancelled")
			}
			return
		}
	}

	// Gateway fallback when no online runner can take the job (or no repo is attached).
	if s.LLM != nil {
		if !allowSyncGateway {
			// Keep the run queued so TriggerPeriodicReview returns immediately;
			// CheckPeriodicReviews dispatches queued runs in the background.
			return
		}
		// Claimed before the gateway is asked: a run this can't claim costs no
		// paid call, and one it did can't be dispatched, and paid for, again.
		rec.Model = "gateway/automation"
		if !s.markPeriodicRunRunning(ctx, runID, p.ID, rec.Model, 0, true) {
			return
		}
		loadPeriodicReviewSchemas()
		var outRaw json.RawMessage
		modelName, aiErr := s.runPeriodicFallbackAI(ctx, "periodic_review", []string{"automation"},
			"You are Waypoint's periodic project health reviewer. Return valid JSON matching the requested schema.",
			gwPrompt, periodicReviewSchema, &outRaw)
		if aiErr == nil {
			rec.Model = cmp(modelName, rec.Model)
			s.finishPrimaryReview(ctx, rec, cfg, ownerID, string(outRaw), outRaw, "")
			return
		}
		if ctx.Err() != nil {
			s.requeuePeriodicRun(context.WithoutCancel(ctx), runID)
			return
		}
		lastErr = aiErr
	}

	why := "no online runner available for configured periodic review models"
	if repoURL == "" && s.LLM == nil {
		why = "project has no attached repository and no LLM gateway is configured"
	} else if lastErr != nil {
		why = fmt.Sprintf("unable to dispatch periodic review: %v", lastErr)
	}
	s.log.WarnContext(ctx, "dispatch periodic review failed", "project", p.Key, "run", runID, "cadence", cadence, "why", why)
	s.failPeriodicReviewRun(ctx, rec, ownerID, why)
}

// requeuePeriodicRun puts back a run whose gateway call a shutdown interrupted,
// for the first tick after the restart.
func (s *Service) requeuePeriodicRun(ctx context.Context, runID int64) {
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		_, err := t.ExecContext(ctx, `
			UPDATE periodic_review_runs SET status = ?, model = ''
			WHERE id = ? AND status = ? AND runner_job_id IS NULL`,
			periodicreview.StatusQueued, runID, periodicreview.StatusRunning)
		return err
	}); err != nil {
		s.log.WarnContext(ctx, "requeue interrupted periodic review", "run", runID, "err", err)
	}
}

// markPeriodicRunRunning moves a run to running, on runner job jobID or, when
// that is 0, on the gateway. With firstDispatch the run must still be queued, so
// a manual trigger and the queued-run sweep cannot both claim it.
func (s *Service) markPeriodicRunRunning(ctx context.Context, runID, projectID int64, model string, jobID int64, firstDispatch bool) bool {
	var updated bool
	onlyFrom := ""
	if firstDispatch {
		onlyFrom = " AND status = '" + periodicreview.StatusQueued + "'"
	}
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		res, err := t.ExecContext(ctx, `
			UPDATE periodic_review_runs
			SET status = ?, model = ?, runner_job_id = ?
			WHERE id = ? AND status NOT IN (?, ?, ?, ?)`+onlyFrom,
			periodicreview.StatusRunning, model, sql.NullInt64{Int64: jobID, Valid: jobID != 0}, runID,
			periodicreview.StatusCancelled, periodicreview.StatusDone, periodicreview.StatusQuiet, periodicreview.StatusFailed,
		)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			updated = true
			t.emit(&Event{Kind: EvPeriodicReview, ProjectID: projectID, Field: "run", New: periodicreview.StatusRunning})
		}
		return nil
	}); err != nil {
		s.log.WarnContext(ctx, "mark periodic review running", "run", runID, "err", err)
	}
	return updated
}

func (s *Service) pollRunningPeriodicReviews(ctx context.Context) {
	ids, err := queryIDs(ctx, s.db.R, `
		SELECT id FROM periodic_review_runs
		WHERE status = ? AND runner_job_id IS NOT NULL
		ORDER BY started_at ASC`,
		periodicreview.StatusRunning,
	)
	if err != nil {
		s.log.WarnContext(ctx, "list running periodic reviews", "err", err)
		return
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		rec, err := s.periodicRunRow(ctx, id)
		if err != nil || rec.Status != periodicreview.StatusRunning || rec.RunnerJobID == nil {
			continue
		}
		job, err := s.stepJobByID(ctx, *rec.RunnerJobID)
		if err != nil {
			s.log.WarnContext(ctx, "read periodic review runner job", "run", id, "job", *rec.RunnerJobID, "err", err)
			continue
		}
		cfg, storedOwnerID, _, _, cfgErr := s.loadPeriodicReviewConfig(ctx, rec.ProjectID)
		if cfgErr != nil {
			s.log.WarnContext(ctx, "load config for running periodic review", "run", id, "err", cfgErr)
			continue
		}
		ownerID, ownerErr := s.pinnedPeriodicRunOwner(ctx, rec, storedOwnerID)
		if ownerErr != nil {
			s.log.WarnContext(ctx, "resolve owner for running periodic review", "run", id, "project", rec.ProjectKey, "err", ownerErr)
		}
		if job == nil {
			s.failPeriodicReviewRun(ctx, rec, ownerID, "runner job is missing")
			continue
		}
		if !job.finished() {
			continue
		}
		switch job.State {
		case "done":
			answer, structured := extractStepJobAnswer(job.Result)
			if _, ok := periodicreview.ParseReviewReport(answer, structured); !ok {
				s.log.WarnContext(ctx, "periodic review runner job returned unparseable structured output",
					"run", rec.ID, "job", job.ID, "model", rec.Model,
					"empty", strings.TrimSpace(answer) == "" && isEmptyStructuredJSON(structured))
				if s.tryFallbackPeriodicModel(ctx, rec, cfg, ownerID) {
					continue
				}
			}
			s.finishPrimaryReview(ctx, rec, cfg, ownerID, answer, structured, job.Tail)
		case "cancelled":
			why := cmp(job.Error, "runner job cancelled")
			nowMS := s.nowMS()
			if err := s.write(ctx, SystemActor(), func(t *tx) error {
				res, err := t.ExecContext(ctx, `
					UPDATE periodic_review_runs
					SET status = ?, error = ?, finished_at = ?
					WHERE id = ? AND status NOT IN (?, ?, ?, ?)`,
					periodicreview.StatusCancelled, why, nowMS, rec.ID,
					periodicreview.StatusCancelled, periodicreview.StatusDone, periodicreview.StatusQuiet, periodicreview.StatusFailed,
				)
				if err != nil {
					return err
				}
				if n, _ := res.RowsAffected(); n > 0 {
					t.emit(&Event{Kind: EvPeriodicReview, ProjectID: rec.ProjectID, Field: "run", New: periodicreview.StatusCancelled})
				}
				return nil
			}); err != nil {
				s.log.WarnContext(ctx, "mark periodic review cancelled", "run", rec.ID, "err", err)
			}
		default:
			why := cmp(job.Error, "runner job "+job.State)
			s.log.WarnContext(ctx, "periodic review runner job failed", "run", rec.ID, "job", job.ID, "model", rec.Model, "state", job.State, "err", why)
			s.notePeriodicJobLimit(ctx, ownerID, job, rec.Model)
			if s.tryFallbackPeriodicModel(ctx, rec, cfg, ownerID) {
				continue
			}
			s.failPeriodicReviewRun(ctx, rec, ownerID, why)
		}
	}
}

func (s *Service) tryFallbackPeriodicModel(ctx context.Context, rec *periodicRunRecord, cfg periodicreview.Config, ownerID int64) bool {
	now := s.now()
	tried, attempts := s.periodicRunTriedModels(ctx, periodicReviewSource, rec.ID)
	if rec.Model != "" {
		tried[rec.Model] = true
	}
	chain := s.periodicPrimaryChain(ctx, ownerID, rec.ProjectID, cfg, now)
	// If the failed model was a quota safety fallback that is no longer in the
	// chain (e.g., primary quota hold cleared mid-run), keep safety candidates
	// available so we can still advance to the next untried model without looping.
	if attempts < maxPeriodicJobAttempts && rec.Model != "" {
		inChain := map[string]bool{}
		for _, m := range chain {
			inChain[m.Label()] = true
		}
		if !inChain[rec.Model] {
			for _, sf := range s.periodicSafetyModels(ctx, ownerID, periodicQuotaSafetyPrimary) {
				if !inChain[sf.Label()] {
					chain = append(chain, sf)
					inChain[sf.Label()] = true
				}
			}
		}
	}

	p, err := s.projectByID(ctx, s.db.R, rec.ProjectID)
	if err != nil {
		return false
	}
	snap, delta, err := rec.reviewInputs()
	if err != nil {
		s.log.WarnContext(ctx, "not retrying periodic review with a fallback model", "run", rec.ID, "err", err)
		return false
	}
	prompt, gwPrompt := buildPeriodicPrompts(rec, p, cfg, snap, delta)
	tokenReadOnly := cfg.ServerWideReadOnly(rec.ServerWide)
	repoURL := s.periodicReviewRepoURL(ctx, rec.ProjectID, cfg.Repo)

	if ownerID != 0 && repoURL != "" && attempts < maxPeriodicJobAttempts {
		for _, m := range chain {
			if tried[m.Label()] {
				continue
			}
			if s.periodicModelQuotaBlocked(ctx, ownerID, rec.ProjectID, m, now) {
				s.log.InfoContext(ctx, "skipping quota-blocked periodic review fallback model", "run", rec.ID, "model", m.Label())
				continue
			}
			inBytes, err := marshalPeriodicAgentJob(m, prompt, repoURL, periodicreview.ReviewReportSchema, AgentEditRun, tokenReadOnly, rec.ServerWide)
			if err != nil {
				continue
			}
			if !s.hasOnlineRunner(ctx, ownerID, JobAgent, inBytes) {
				continue
			}
			job, err := s.EnqueueRunnerJob(ctx, SystemActor(), RunnerJobInput{
				Kind:      JobAgent,
				OwnerID:   ownerID,
				ProjectID: rec.ProjectID,
				Source:    periodicReviewSource,
				SourceID:  rec.ID,
				Timeout:   periodicReviewTimeout,
				Input:     inBytes,
			})
			if err != nil {
				s.log.WarnContext(ctx, "enqueue fallback periodic review job", "run", rec.ID, "model", m.Label(), "err", err)
				continue
			}
			if !s.markPeriodicRunRunning(ctx, rec.ID, rec.ProjectID, m.Label(), job.ID, false) {
				s.cancelStepJob(ctx, job.ID, "periodic review already finalized or cancelled")
				return true
			}
			s.log.InfoContext(ctx, "retrying failed periodic review with fallback model", "run", rec.ID, "from", rec.Model, "to", m.Label(), "job", job.ID)
			return true
		}
	}

	// If no runner fallback could run (e.g., quota exhausted across runners),
	// fall back to the LLM gateway when configured.
	if s.LLM != nil {
		origModel := rec.Model
		origJobID := rec.RunnerJobID
		rec.Model = "gateway/automation"
		if !s.markPeriodicRunRunning(ctx, rec.ID, rec.ProjectID, rec.Model, 0, false) {
			return true
		}
		rec.RunnerJobID = nil
		loadPeriodicReviewSchemas()
		var outRaw json.RawMessage
		modelName, aiErr := s.runPeriodicFallbackAI(ctx, "periodic_review", []string{"automation"},
			"You are Waypoint's periodic project health reviewer. Return valid JSON matching the requested schema.",
			gwPrompt, periodicReviewSchema, &outRaw)
		if aiErr == nil {
			rec.Model = cmp(modelName, rec.Model)
			s.finishPrimaryReview(ctx, rec, cfg, ownerID, string(outRaw), outRaw, "")
			return true
		}
		if ctx.Err() != nil {
			s.requeuePeriodicRun(context.WithoutCancel(ctx), rec.ID)
			return true
		}
		var origID int64
		if origJobID != nil {
			origID = *origJobID
		}
		// Best-effort restore so a concurrent/subsequent poll sees the original
		// runner model/job. Even if this write fails transiently, rec.Model and
		// rec.RunnerJobID are restored below and persisted atomically by
		// finishPrimaryReview / failPeriodicReviewRun under their own
		// terminal-state SQL guards (6312.3, 6402.2).
		_ = s.markPeriodicRunRunning(ctx, rec.ID, rec.ProjectID, origModel, origID, false)
		rec.Model = origModel
		rec.RunnerJobID = origJobID
		s.log.WarnContext(ctx, "gateway fallback after failed periodic review runner job failed", "run", rec.ID, "err", aiErr)
	}
	return false
}

func (s *Service) finishPrimaryReview(
	ctx context.Context,
	rec *periodicRunRecord,
	cfg periodicreview.Config,
	ownerID int64,
	answer string,
	structured json.RawMessage,
	logTail string,
) {
	rep, ok := periodicreview.ParseReviewReport(answer, structured)
	if !ok {
		rep = periodicreview.ReviewReport{
			Summary:       excerpt(cmp(strings.TrimSpace(answer), "Periodic review completed without structured JSON output."), 500),
			OverallStatus: "attention",
			CheckResults:  []periodicreview.CheckResult{},
			Findings: []periodicreview.Finding{
				{
					CheckID:    "output_format",
					Title:      "Reviewer output was not valid structured JSON",
					Severity:   "medium",
					Confidence: "high",
					Recurrence: "new",
					Summary:    "The primary periodic reviewer finished without emitting valid structured JSON.",
					Evidence:   excerpt(cmp(strings.TrimSpace(answer), "(empty output)"), 300),
				},
			},
		}
	}

	// Only reads: the reviewer filed these itself, with its job's token, while
	// the job ran. Nothing is filed here, for a cancelled run or any other.
	filedIssues, filedRequests := s.checkFiledItems(ctx, rec, cfg, &rep)
	checkAutoFixes(rec, cfg, &rep)

	repBytes, _ := json.Marshal(rep)
	issuesBytes, _ := json.Marshal(filedIssues)
	reqsBytes, _ := json.Marshal(filedRequests)

	// Persist primary report with cancel guard before anything here that writes
	// outside the run (its Page, the verifier job, notices), so a cancelled run
	// never produces side effects or overwrites its status.
	var updated bool
	var runnerJobID sql.NullInt64
	if rec.RunnerJobID != nil && *rec.RunnerJobID != 0 {
		runnerJobID = sql.NullInt64{Int64: *rec.RunnerJobID, Valid: true}
	}
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		res, err := t.ExecContext(ctx, `
			UPDATE periodic_review_runs
			SET model = ?, runner_job_id = ?, report_json = ?, report_text = ?, findings_count = ?,
				filed_issues_json = ?, filed_requests_json = ?
			WHERE id = ? AND status NOT IN (?, ?, ?, ?)`,
			rec.Model, runnerJobID, string(repBytes), answer, len(rep.Findings),
			string(issuesBytes), string(reqsBytes),
			rec.ID,
			periodicreview.StatusCancelled, periodicreview.StatusDone, periodicreview.StatusQuiet, periodicreview.StatusFailed,
		)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			updated = true
		}
		return nil
	}); err != nil {
		s.log.WarnContext(ctx, "save periodic review report", "run", rec.ID, "err", err)
		return
	}
	if !updated {
		return
	}
	rec.ReportJSON = string(repBytes)
	rec.ReportText = answer
	rec.FindingsCount = len(rep.Findings)
	rec.FiledIssuesJSON = string(issuesBytes)
	rec.FiledRequestsJSON = string(reqsBytes)

	snap := unmarshalSnapshot(rec.SnapshotJSON)
	delta := unmarshalDelta(rec.DeltasJSON)

	// Persist a readable report Page in the project, unless the run was
	// collected with server-wide telemetry: its report may quote that, and a
	// project page is readable by whoever joins the project later. Such a
	// report stays on the run, which visibleTo shows to admins only.
	var pageID *int64
	var pg *Page
	if !rec.ServerWide {
		label := titleCadence(rec.Cadence)
		if rec.TriggerKind == periodicreview.TriggerIncident {
			label = "Incident"
		}
		pageTitle := fmt.Sprintf("%s Health Review · %s", label, rec.PeriodKey)
		pageBody := renderPeriodicReviewPageBody(rec, rep, snap, delta)
		pageCat := "note"
		var pageErr error
		pg, pageErr = s.CreatePage(ctx, periodicReviewPageActor(rec.Model), PageInput{
			Title:    &pageTitle,
			Body:     &pageBody,
			Category: &pageCat,
			Project:  Some(rec.ProjectKey),
		})
		if pageErr != nil {
			s.log.WarnContext(ctx, "create periodic review report page", "run", rec.ID, "project", rec.ProjectKey, "err", pageErr)
			pg = nil
		}
	}
	if pg != nil {
		pageID = &pg.ID
		rec.PageID = pageID
		var linked bool
		if err := s.write(ctx, SystemActor(), func(t *tx) error {
			res, err := t.ExecContext(ctx, `
				UPDATE periodic_review_runs SET page_id = ?
				WHERE id = ? AND status NOT IN (?, ?, ?, ?)`,
				pg.ID, rec.ID,
				periodicreview.StatusCancelled, periodicreview.StatusDone, periodicreview.StatusQuiet, periodicreview.StatusFailed,
			)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				linked = true
			}
			return nil
		}); err != nil {
			s.log.WarnContext(ctx, "link periodic review report page", "run", rec.ID, "page", pg.ID, "err", err)
		} else if !linked {
			// The run was cancelled after the report save: don't leave an orphan Page.
			if derr := s.DeletePage(ctx, SystemActor(), pg.ID); derr != nil {
				s.log.WarnContext(ctx, "delete orphan periodic review report page", "run", rec.ID, "page", pg.ID, "err", derr)
			}
			rec.PageID = nil
			return
		}
	}

	// Optional cheap coverage verification pass.
	enabledChecks := periodicChecksForRun(rec, cfg)
	if cfg.VerifyCoverage && len(enabledChecks) > 0 {
		vPrompt := periodicreview.BuildVerifyPrompt(rec.Cadence, enabledChecks, answer, &rep, logTail)
		repoURL := s.periodicReviewRepoURL(ctx, rec.ProjectID, cfg.Repo)
		now := s.now()

		if repoURL != "" && ownerID != 0 {
			for _, vm := range s.periodicVerifyChain(ctx, ownerID, rec.ProjectID, cfg, now) {
				if s.periodicModelQuotaBlocked(ctx, ownerID, rec.ProjectID, vm, now) {
					s.log.InfoContext(ctx, "skipping quota-blocked periodic review verifier model", "run", rec.ID, "model", vm.Label())
					continue
				}
				verifyInBytes, err := marshalPeriodicAgentJob(vm, vPrompt, repoURL, periodicreview.VerificationSchema, AgentRead, false, rec.ServerWide)
				if err != nil || !s.hasOnlineRunner(ctx, ownerID, JobReview, verifyInBytes) {
					continue
				}
				vJob, err := s.EnqueueRunnerJob(ctx, SystemActor(), RunnerJobInput{
					Kind:      JobReview,
					OwnerID:   ownerID,
					ProjectID: rec.ProjectID,
					Source:    periodicReviewVerifySrc,
					SourceID:  rec.ID,
					Timeout:   periodicReviewVerifyTime,
					Input:     verifyInBytes,
				})
				if err != nil {
					s.log.WarnContext(ctx, "enqueue periodic review verifier job", "run", rec.ID, "model", vm.Label(), "err", err)
					continue
				}
				var markedVerifying bool
				if werr := s.write(ctx, SystemActor(), func(t *tx) error {
					res, err := t.ExecContext(ctx, `
						UPDATE periodic_review_runs SET status = ?, verify_job_id = ?
						WHERE id = ? AND status NOT IN (?, ?, ?, ?)`,
						periodicreview.StatusVerifying, vJob.ID, rec.ID,
						periodicreview.StatusCancelled, periodicreview.StatusDone, periodicreview.StatusQuiet, periodicreview.StatusFailed,
					)
					if err != nil {
						return err
					}
					if n, _ := res.RowsAffected(); n > 0 {
						markedVerifying = true
						t.emit(&Event{Kind: EvPeriodicReview, ProjectID: rec.ProjectID, Field: "run", New: periodicreview.StatusVerifying})
					}
					return nil
				}); werr != nil {
					s.log.WarnContext(ctx, "mark periodic review verifying", "run", rec.ID, "err", werr)
				}
				if !markedVerifying {
					s.cancelStepJob(ctx, vJob.ID, "periodic review already finalized or cancelled")
				}
				return
			}
		}

		// Fast gateway verification fallback: try verify_review chain, then automation,
		// while recording ai_calls under "periodic_verify" instead of conflating with
		// user automations or PR verify_review.
		if s.LLM != nil {
			loadPeriodicReviewSchemas()
			var vRaw json.RawMessage
			_, vErr := s.runPeriodicFallbackAI(ctx, "periodic_verify", []string{"verify_review", "automation"},
				"You are an independent coverage verifier. Return strict JSON matching the requested schema.",
				vPrompt, periodicVerifySchema, &vRaw)
			if vErr == nil {
				s.finishVerification(ctx, rec, ownerID, enabledChecks, string(vRaw), vRaw, nil)
				return
			}
			s.log.WarnContext(ctx, "gateway periodic review verification failed", "run", rec.ID, "err", vErr)
			s.finishVerification(ctx, rec, ownerID, enabledChecks, "", nil, vErr)
			return
		}

		// Fail-closed: neither verifier runner nor gateway is available.
		skipped := periodicreview.VerificationReport{
			Summary:    "Coverage verification skipped: no online verifier runner or LLM gateway available.",
			Checks:     []periodicreview.CheckVerification{},
			AllChecked: false,
		}
		covFalse := false
		skipBytes, _ := json.Marshal(skipped)
		var wroteSkip bool
		if werr := s.write(ctx, SystemActor(), func(t *tx) error {
			res, err := t.ExecContext(ctx, `
				UPDATE periodic_review_runs SET verification_json = ?, coverage_verified = ?
				WHERE id = ? AND status NOT IN (?, ?, ?, ?)`,
				string(skipBytes), boolInt(covFalse), rec.ID,
				periodicreview.StatusCancelled, periodicreview.StatusDone, periodicreview.StatusQuiet, periodicreview.StatusFailed,
			)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				wroteSkip = true
			}
			return nil
		}); werr != nil {
			s.log.WarnContext(ctx, "save skipped periodic review verification", "run", rec.ID, "err", werr)
		}
		if !wroteSkip {
			return
		}
		if rec.PageID != nil && *rec.PageID > 0 {
			section := renderVerificationMarkdown(skipped)
			if _, err := s.UpdatePage(ctx, periodicReviewPageActor(rec.Model), *rec.PageID, PageInput{
				AppendBody: &section,
			}); err != nil {
				s.log.WarnContext(ctx, "append skipped verification to periodic review page", "run", rec.ID, "page", *rec.PageID, "err", err)
			}
		}
		s.finalizePeriodicReviewRun(ctx, rec, ownerID, &rep, filedRequests, &covFalse)
		return
	}

	s.finalizePeriodicReviewRun(ctx, rec, ownerID, &rep, filedRequests, nil)
}

// checkFiledItems keeps only the filed items the reviewer reported that it
// made: a task or request in the run's project (a request may also be the
// job owner's own) created since the run started, or a comment made since
// then on one of the project's issues, each written by the reviewer's job (see
// periodicReviewer), not by a person or another agent. It splits them into
// issues and requests and clears a finding's filed_key that names nothing kept.
// What it drops, and anything filed while that kind of auto-filing is off (the
// prompt alone can't stop the agent), is added to rep as a finding, so owners
// see it instead of a link to nothing.
//
// It checks only facts the database records (who wrote a row, where and when),
// never the text the reviewer wrote. What keeps server-wide telemetry out of
// filed items is that the agent of a run collected with it can't write
// (AgentJob.TokenReadOnly), unless an admin allowed it to.
func (s *Service) checkFiledItems(ctx context.Context, rec *periodicRunRecord, cfg periodicreview.Config, rep *periodicreview.ReviewReport) (issues, requests []periodicreview.FiledItem) {
	issues, requests = []periodicreview.FiledItem{}, []periodicreview.FiledItem{}
	since := rec.StartedAt.UnixMilli()
	by, byErr := s.periodicReviewer(ctx, rec)
	if byErr != nil {
		s.log.WarnContext(ctx, "read periodic review job's agent", "run", rec.ID, "err", byErr)
	}
	serverWideReadOnly := cfg.ServerWideReadOnly(rec.ServerWide)
	kept := map[string]bool{}
	var missing, offPolicy []string
	for _, fi := range rep.FiledItems {
		fi.Key = strings.TrimSpace(fi.Key)
		kind := strings.ToLower(strings.TrimSpace(fi.Kind))
		var ok bool
		var err error
		switch {
		case byErr != nil:
			err = byErr
		case kind == "request":
			ok, err = s.filedRequestExists(ctx, rec, by, fi.Key, since)
		default:
			ok, err = s.filedIssueExists(ctx, rec.ProjectID, by, fi.Key, since, kind == "comment")
		}
		if err != nil {
			// Waypoint couldn't look: keep what the reviewer said rather than call it made up.
			s.log.WarnContext(ctx, "check periodic review filed item", "run", rec.ID, "key", fi.Key, "err", err)
			ok = true
		}
		if !ok {
			missing = append(missing, cmp(fi.Key, "(no key)"))
			continue
		}
		kept[strings.ToUpper(fi.Key)] = true
		switch kind {
		case "request":
			requests = append(requests, fi)
			if !cfg.AutoFileRequests || serverWideReadOnly {
				offPolicy = append(offPolicy, fi.Key)
			}
		default:
			issues = append(issues, fi)
			if (kind != "comment" && !cfg.AutoFileTasks) || serverWideReadOnly {
				offPolicy = append(offPolicy, fi.Key)
			}
		}
	}
	rep.FiledItems = append(append([]periodicreview.FiledItem{}, issues...), requests...)
	for i := range rep.Findings {
		if k := strings.TrimSpace(rep.Findings[i].FiledKey); k != "" && !kept[strings.ToUpper(k)] {
			rep.Findings[i].FiledKey = ""
		}
	}
	if len(missing) > 0 {
		rep.Findings = append(rep.Findings, periodicreview.Finding{
			CheckID:    "filed_items",
			Title:      "Reviewer reported filing items that Waypoint can't find",
			Severity:   "medium",
			Confidence: "high",
			Recurrence: "new",
			Summary:    "The reviewer listed filed tasks, requests or comments that don't exist in this project or weren't made during the run; they were left out of the run's filed items.",
			Evidence:   strings.Join(missing, ", "),
		})
	}
	if len(offPolicy) > 0 {
		rep.Findings = append(rep.Findings, periodicreview.Finding{
			CheckID:            "filing_policy",
			Title:              "Reviewer filed items while auto-filing was off",
			Severity:           "high",
			Confidence:         "high",
			Recurrence:         "new",
			Summary:            "The review's settings turn off auto-filing for these, but the reviewer filed them anyway.",
			Evidence:           strings.Join(offPolicy, ", "),
			RecommendedAction:  "Review the filed items and close any that aren't wanted.",
			NeedsHumanDecision: true,
		})
	}
	return issues, requests
}

// checkAutoFixes adds a finding to rep when the reviewer reports a fix of its
// own though the run's settings gave it no leave to: the prompt alone can't
// stop it, so owners are told. Only the schema's "fixed" says that something
// changed; "failed" and "skipped" say that nothing did, and the report lists
// them anyway. Any other outcome isn't interpreted: a low finding quotes it.
func checkAutoFixes(rec *periodicRunRecord, cfg periodicreview.Config, rep *periodicreview.ReviewReport) {
	if cfg.AutoFixSafe && !cfg.ServerWideReadOnly(rec.ServerWide) {
		return
	}
	var changed, unclear []string
	for _, fx := range rep.AutoFixes {
		what := strings.TrimSpace(fx.Action + " " + fx.Target)
		switch outcome := strings.TrimSpace(fx.Outcome); strings.ToLower(outcome) {
		case "fixed":
			changed = append(changed, what)
		case "failed", "skipped":
		default:
			unclear = append(unclear, what+": "+cmp(outcome, "(no outcome)"))
		}
	}
	if len(changed) > 0 {
		rep.Findings = append(rep.Findings, periodicreview.Finding{
			CheckID:            "auto_fix_policy",
			Title:              "Reviewer made changes while auto-fixing was off",
			Severity:           "high",
			Confidence:         "high",
			Recurrence:         "new",
			Summary:            "The review's settings don't let this run fix things itself, but the reviewer reports that it did.",
			Evidence:           strings.Join(changed, ", "),
			RecommendedAction:  "Check these changes and undo any that aren't wanted.",
			NeedsHumanDecision: true,
		})
	}
	if len(unclear) > 0 {
		rep.Findings = append(rep.Findings, periodicreview.Finding{
			CheckID:    "auto_fix_policy",
			Title:      "Reviewer listed fixes without a clear outcome while auto-fixing was off",
			Severity:   "low",
			Confidence: "low",
			Recurrence: "new",
			Summary:    "The review's settings don't let this run fix things itself. The reviewer listed these with an outcome other than fixed, failed or skipped, so Waypoint can't tell whether anything changed.",
			Evidence:   strings.Join(unclear, ", "),
		})
	}
}

// periodicReviewer is who wrote what a review run's agent filed: the account
// and agent identity its job's token carries. Both come from the job itself:
// its token is minted for the job's owner (only a runner of the job's owner
// claims it) as jobTokenAgent's agent. The config's owner at finish time is
// not it: a save or a demotion while the run was in flight changes that
// without changing who filed. A run without a runner job (the gateway's) or
// whose job got no token or a read-only one could file nothing, so its agent
// is "".
type periodicReviewer struct {
	user  int64
	agent string
}

func (s *Service) periodicReviewer(ctx context.Context, rec *periodicRunRecord) (periodicReviewer, error) {
	var by periodicReviewer
	if rec.RunnerJobID == nil {
		return by, nil
	}
	var kind, input string
	err := s.db.R.QueryRowContext(ctx, `SELECT owner_id, kind, input FROM runner_jobs WHERE id = ?`, *rec.RunnerJobID).Scan(&by.user, &kind, &input)
	if errors.Is(err, sql.ErrNoRows) {
		return periodicReviewer{}, nil
	}
	if err != nil {
		return periodicReviewer{}, err
	}
	if !jobTokenReadOnly(kind, json.RawMessage(input)) {
		by.agent, _ = jobTokenAgent(kind, json.RawMessage(input))
	}
	return by, nil
}

// wroteSQL is the condition that a row of table alias t was written by the
// reviewer, with its arguments: its user column and agent column match. When
// the job's agent is a tool's generic name (a job naming no model), Waypoint
// may have recorded the session's model in its place, so any agent on the
// owner's account counts. Nothing matches when the run's agent could file
// nothing.
func (by periodicReviewer) wroteSQL(userCol, agentCol string) (string, []any) {
	switch {
	case by.agent == "" || by.user == 0:
		return "0", nil
	case agentTools[by.agent]:
		return userCol + " = ? AND " + agentCol + " <> ''", []any{by.user}
	}
	return userCol + " = ? AND " + agentCol + " = ?", []any{by.user, by.agent}
}

// filedIssueExists: key names an issue of the project created since since,
// or for a comment, one that has a comment created since since; either written
// by the reviewer (by), not by a person or another agent. Like a request, every
// kind must have been made during the run. The error is only for a failed
// lookup, not for a key that names nothing.
func (s *Service) filedIssueExists(ctx context.Context, projectID int64, by periodicReviewer, key string, since int64, comment bool) (bool, error) {
	if key == "" {
		return false, nil
	}
	id, err := s.resolveIssueID(ctx, s.db.R, key)
	if errors.Is(err, ErrNotFound) || IsInvalid(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var n int
	if !comment {
		wrote, args := by.wroteSQL("coalesce(reporter_id, 0)", "reporter_agent")
		err = s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM issues WHERE id = ? AND project_id = ? AND created_at >= ? AND `+wrote,
			append([]any{id, projectID, since}, args...)...).Scan(&n)
		return n > 0, err
	}
	wrote, args := by.wroteSQL("coalesce(c.author_id, 0)", "c.agent")
	err = s.db.R.QueryRowContext(ctx, `
		SELECT count(*)
		FROM comments c JOIN issues i ON i.id = c.issue_id
		WHERE c.issue_id = ? AND i.project_id = ? AND c.created_at >= ? AND `+wrote,
		append([]any{id, projectID, since}, args...)...).Scan(&n)
	return n > 0, err
}

// filedRequestExists: key ("R-3", "KEY:R-3", "me:R-3") names a request of
// the run's project, or of the runner owner's own, created since since by the
// reviewer (by).
func (s *Service) filedRequestExists(ctx context.Context, rec *periodicRunRecord, by periodicReviewer, key string, since int64) (bool, error) {
	m := requestRefRE.FindStringSubmatch(key)
	if m == nil {
		return false, nil
	}
	number, err := strconv.Atoi(m[2])
	if err != nil {
		return false, nil //nolint:nilerr // a number too big to be a request's names none
	}
	prefix := strings.TrimSpace(m[1])
	// A request's user_id is whoever filed it (and whom its answer is for).
	wrote, args := by.wroteSQL("user_id", "agent")
	var n int
	switch {
	case strings.EqualFold(prefix, "me"):
		err = s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM requests WHERE project_id IS NULL AND number = ? AND created_at >= ? AND `+wrote,
			append([]any{number, since}, args...)...).Scan(&n)
	case prefix == "" || strings.EqualFold(prefix, rec.ProjectKey):
		err = s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM requests WHERE project_id = ? AND number = ? AND created_at >= ? AND `+wrote,
			append([]any{rec.ProjectID, number, since}, args...)...).Scan(&n)
	default:
		return false, nil
	}
	return n > 0, err
}

func (s *Service) pollVerifyingPeriodicReviews(ctx context.Context) {
	ids, err := queryIDs(ctx, s.db.R, `
		SELECT id FROM periodic_review_runs
		WHERE status = ? AND verify_job_id IS NOT NULL
		ORDER BY started_at ASC`,
		periodicreview.StatusVerifying,
	)
	if err != nil {
		s.log.WarnContext(ctx, "list verifying periodic reviews", "err", err)
		return
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		rec, err := s.periodicRunRow(ctx, id)
		if err != nil || rec.Status != periodicreview.StatusVerifying || rec.VerifyJobID == nil {
			continue
		}
		job, err := s.stepJobByID(ctx, *rec.VerifyJobID)
		if err != nil {
			s.log.WarnContext(ctx, "read periodic review verify job", "run", id, "job", *rec.VerifyJobID, "err", err)
			continue
		}
		cfg, storedOwnerID, _, _, cfgErr := s.loadPeriodicReviewConfig(ctx, rec.ProjectID)
		if cfgErr != nil {
			s.log.WarnContext(ctx, "load config for verifying periodic review", "run", id, "err", cfgErr)
			continue
		}
		ownerID, ownerErr := s.pinnedPeriodicRunOwner(ctx, rec, storedOwnerID)
		if ownerErr != nil {
			s.log.WarnContext(ctx, "resolve owner for verifying periodic review", "run", id, "project", rec.ProjectKey, "err", ownerErr)
		}
		enabledChecks := periodicChecksForRun(rec, cfg)
		if job == nil {
			s.finishVerification(ctx, rec, ownerID, enabledChecks, "", nil, errors.New("verifier job is missing"))
			continue
		}
		if !job.finished() {
			continue
		}
		if job.State != "done" {
			s.notePeriodicJobLimit(ctx, ownerID, job, "")
			if s.tryFallbackPeriodicVerify(ctx, rec, cfg, ownerID, enabledChecks, job) {
				continue
			}
			s.finishVerification(ctx, rec, ownerID, enabledChecks, "", nil, fmt.Errorf("verifier job %s: %s", job.State, cmp(job.Error, job.State)))
			continue
		}
		vAnswer, vStructured := extractStepJobAnswer(job.Result)
		if _, ok := periodicreview.ParseVerificationReport(vAnswer, vStructured, enabledChecks); !ok {
			s.log.WarnContext(ctx, "periodic review verifier job returned unparseable structured output",
				"run", rec.ID, "job", job.ID,
				"empty", strings.TrimSpace(vAnswer) == "" && isEmptyStructuredJSON(vStructured))
			if s.tryFallbackPeriodicVerify(ctx, rec, cfg, ownerID, enabledChecks, job) {
				continue
			}
		}
		s.finishVerification(ctx, rec, ownerID, enabledChecks, vAnswer, vStructured, nil)
	}
}

func (s *Service) finishVerification(
	ctx context.Context,
	rec *periodicRunRecord,
	ownerID int64,
	enabledChecks []periodicreview.CheckConfig,
	vAnswer string,
	vStructured json.RawMessage,
	verErr error,
) {
	var vRep periodicreview.VerificationReport
	var covVerified bool
	if verErr != nil {
		vRep = periodicreview.VerificationReport{
			Summary:    fmt.Sprintf("Coverage verification failed: %v", verErr),
			Checks:     []periodicreview.CheckVerification{},
			AllChecked: false,
		}
		covVerified = false
	} else if parsed, ok := periodicreview.ParseVerificationReport(vAnswer, vStructured, enabledChecks); ok {
		vRep = parsed
		if vRep.Checks == nil {
			vRep.Checks = []periodicreview.CheckVerification{}
		}
		covVerified = parsed.AllChecked
	} else {
		vRep = periodicreview.VerificationReport{
			Summary:    "Coverage verification failed: verifier returned unparseable output.",
			Checks:     []periodicreview.CheckVerification{},
			AllChecked: false,
		}
		covVerified = false
	}

	vBytes, _ := json.Marshal(vRep)
	var updated bool
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		res, err := t.ExecContext(ctx, `
			UPDATE periodic_review_runs
			SET verification_json = ?, coverage_verified = ?
			WHERE id = ? AND status NOT IN (?, ?, ?, ?)`,
			string(vBytes), boolInt(covVerified), rec.ID,
			periodicreview.StatusCancelled, periodicreview.StatusDone, periodicreview.StatusQuiet, periodicreview.StatusFailed,
		)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			updated = true
		}
		return nil
	}); err != nil {
		s.log.WarnContext(ctx, "save periodic review verification", "run", rec.ID, "err", err)
		return
	}
	if !updated {
		return
	}

	if rec.PageID != nil && *rec.PageID > 0 {
		section := renderVerificationMarkdown(vRep)
		if _, err := s.UpdatePage(ctx, periodicReviewPageActor(rec.Model), *rec.PageID, PageInput{
			AppendBody: &section,
		}); err != nil {
			s.log.WarnContext(ctx, "append verification to periodic review page", "run", rec.ID, "page", *rec.PageID, "err", err)
		}
	}

	rep := unmarshalReviewReport(rec.ReportJSON)
	filedReqs := unmarshalFiledItems(rec.FiledRequestsJSON)
	s.finalizePeriodicReviewRun(ctx, rec, ownerID, rep, filedReqs, &covVerified)
}

func (s *Service) finalizePeriodicReviewRun(
	ctx context.Context,
	rec *periodicRunRecord,
	ownerID int64,
	rep *periodicreview.ReviewReport,
	filedRequests []periodicreview.FiledItem,
	coverageVerified *bool,
) {
	nowMS := s.nowMS()
	var updated bool
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		res, err := t.ExecContext(ctx, `
			UPDATE periodic_review_runs
			SET status = ?, finished_at = ?
			WHERE id = ? AND status NOT IN (?, ?, ?, ?)`,
			periodicreview.StatusDone, nowMS, rec.ID,
			periodicreview.StatusCancelled, periodicreview.StatusDone, periodicreview.StatusQuiet, periodicreview.StatusFailed,
		)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			updated = true
			t.emit(&Event{Kind: EvPeriodicReview, ProjectID: rec.ProjectID, Field: "run", New: periodicreview.StatusDone})
		}
		return nil
	}); err != nil {
		s.log.WarnContext(ctx, "finalize periodic review run", "run", rec.ID, "err", err)
		return
	}
	if !updated {
		return
	}

	// Quiet when clean (WP-ADR4): notify owners only when high-severity findings,
	// filed human requests, unverified coverage, or unstructured output require attention.
	highFinding := false
	formatError := false
	if rep != nil {
		for _, f := range rep.Findings {
			sev := strings.ToLower(strings.TrimSpace(f.Severity))
			if sev == "high" || sev == "critical" {
				highFinding = true
			}
			if f.CheckID == "output_format" {
				formatError = true
			}
		}
	}
	coverageGap := coverageVerified != nil && !*coverageVerified
	if !highFinding && len(filedRequests) == 0 && !coverageGap && !formatError {
		return
	}

	var reasons []string
	if rec.FindingsCount > 0 {
		reasons = append(reasons, fmt.Sprintf("%d finding(s)", rec.FindingsCount))
	}
	if len(filedRequests) > 0 {
		reasons = append(reasons, fmt.Sprintf("%d request(s)", len(filedRequests)))
	}
	if coverageGap {
		reasons = append(reasons, "incomplete check coverage")
	}
	if formatError {
		reasons = append(reasons, "unstructured reviewer output")
	}
	runLabel := rec.Cadence
	if rec.TriggerKind == periodicreview.TriggerIncident {
		runLabel = periodicreview.TriggerIncident
	}
	title := fmt.Sprintf("%s %s health review: %s", rec.ProjectKey, runLabel, strings.Join(reasons, ", "))
	body := ""
	if rep != nil {
		body = rep.Summary
	}
	link := fmt.Sprintf("/p/%s/settings?tab=health-reviews", rec.ProjectKey)
	if rec.PageID != nil && *rec.PageID > 0 {
		link = fmt.Sprintf("/pages/%d", *rec.PageID)
	}
	s.notifyPeriodicReviewOwners(ctx, rec, ownerID, title, body, link)
}

func (s *Service) failPeriodicReviewRun(ctx context.Context, rec *periodicRunRecord, ownerID int64, why string) {
	nowMS := s.nowMS()
	var updated bool
	var runnerJobID sql.NullInt64
	if rec.RunnerJobID != nil && *rec.RunnerJobID != 0 {
		runnerJobID = sql.NullInt64{Int64: *rec.RunnerJobID, Valid: true}
	}
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		res, err := t.ExecContext(ctx, `
			UPDATE periodic_review_runs
			SET status = ?, model = ?, runner_job_id = ?, error = ?, finished_at = ?
			WHERE id = ? AND status NOT IN (?, ?, ?, ?)`,
			periodicreview.StatusFailed, rec.Model, runnerJobID, why, nowMS, rec.ID,
			periodicreview.StatusCancelled, periodicreview.StatusDone, periodicreview.StatusQuiet, periodicreview.StatusFailed,
		)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			updated = true
			t.emit(&Event{Kind: EvPeriodicReview, ProjectID: rec.ProjectID, Field: "run", New: periodicreview.StatusFailed})
		}
		return nil
	}); err != nil {
		s.log.WarnContext(ctx, "mark periodic review failed", "run", rec.ID, "err", err)
		return
	}
	if !updated {
		return
	}
	runLabel := rec.Cadence
	if rec.TriggerKind == periodicreview.TriggerIncident {
		runLabel = periodicreview.TriggerIncident
	}
	title := fmt.Sprintf("%s %s health review failed", rec.ProjectKey, runLabel)
	link := fmt.Sprintf("/p/%s/settings?tab=health-reviews", rec.ProjectKey)
	s.notifyPeriodicReviewOwners(ctx, rec, ownerID, title, why, link)
}

// notifyPeriodicReviewOwners notifies the review's owner and the project's
// owners. A non-admin recipient of a server-wide run's notice learns only that
// there is one: its title counts findings and its body is the reviewer's text
// or the failure's, as visibleTo withholds.
func (s *Service) notifyPeriodicReviewOwners(ctx context.Context, rec *periodicRunRecord, ownerID int64, title, body, link string) {
	projectID := rec.ProjectID
	recipients := map[int64]bool{}
	var ordered []int64
	add := func(uid int64) {
		if uid > 0 && !recipients[uid] {
			recipients[uid] = true
			ordered = append(ordered, uid)
		}
	}
	if ownerID > 0 {
		add(ownerID)
	}
	rows, err := s.db.R.QueryContext(ctx, `
		SELECT user_id FROM project_members
		WHERE project_id = ? AND role = 'owner'
		ORDER BY created_at, user_id`,
		projectID,
	)
	if err != nil {
		s.log.WarnContext(ctx, "list project owners for periodic review notice", "project_id", projectID, "err", err)
	} else {
		for rows.Next() {
			var uid int64
			if scanErr := rows.Scan(&uid); scanErr != nil {
				s.log.WarnContext(ctx, "scan project owner for periodic review notice", "project_id", projectID, "err", scanErr)
				break
			}
			add(uid)
		}
		if rowsErr := rows.Err(); rowsErr != nil {
			s.log.WarnContext(ctx, "iterate project owners for periodic review notice", "project_id", projectID, "err", rowsErr)
		}
		_ = rows.Close()
	}
	if len(ordered) == 0 {
		return
	}
	admins := map[int64]bool{}
	if rec.ServerWide {
		for _, uid := range ordered {
			ok, err := s.userIsAdmin(ctx, uid)
			if err != nil {
				s.log.WarnContext(ctx, "check periodic review notice recipient admin", "project_id", projectID, "user", uid, "err", err)
			}
			admins[uid] = ok && err == nil
		}
	}
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		for _, uid := range ordered {
			tt, b := title, body
			if rec.ServerWide && !admins[uid] {
				tt, b = fmt.Sprintf("%s %s health review needs attention", rec.ProjectKey, rec.Cadence), periodicWithheldNote
			}
			if _, err := t.storeNotice(ctx, uid, NotifyAudit, tt, b, link); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		s.log.WarnContext(ctx, "notify periodic review owners", "project_id", projectID, "err", err)
	}
}

// ── Internal helpers ────────────────────────────────────────────────────────

func (s *Service) loadPeriodicReviewConfig(ctx context.Context, projectID int64) (periodicreview.Config, int64, *time.Time, bool, error) {
	var ownerID, updatedAt int64
	var raw string
	err := s.db.R.QueryRowContext(ctx, `
		SELECT coalesce(owner_user_id, 0), config_json, updated_at
		FROM periodic_review_configs
		WHERE project_id = ?`,
		projectID,
	).Scan(&ownerID, &raw, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return periodicreview.DefaultConfig(), 0, nil, false, nil
	}
	if err != nil {
		return periodicreview.Config{}, 0, nil, false, err
	}
	cfg := periodicreview.Config{IncidentTrigger: periodicreview.DefaultIncidentTriggerConfig()}
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return periodicreview.Config{}, 0, nil, false, fmt.Errorf("parse periodic review config: %w", err)
	}
	norm, err := periodicreview.NormalizeConfig(cfg)
	if err != nil {
		return periodicreview.Config{}, 0, nil, false, err
	}
	t := msTime(updatedAt)
	return norm, ownerID, &t, true, nil
}

// periodicRunSelect reads runs for scanPeriodicRun. A list leaves out
// (full=false) the big columns no summary uses.
func periodicRunSelect(full bool) string {
	big := `'', '', ''`
	if full {
		big = `r.snapshot_json, r.deltas_json, r.report_text`
	}
	return `
		SELECT r.id, r.project_id, coalesce(r.owner_user_id, 0), p.key, r.cadence, r.period_key, r.trigger_kind, r.status, r.model,
			r.runner_job_id, r.verify_job_id, r.page_id, coalesce(pg.category, ''), pg.number, r.server_wide,
			` + big + `, r.report_json, r.verification_json,
			r.findings_count, r.filed_issues_json, r.filed_requests_json, r.coverage_verified,
			r.error, r.started_at, r.finished_at
		FROM periodic_review_runs r
		JOIN projects p ON p.id = r.project_id
		LEFT JOIN pages pg ON pg.id = r.page_id`
}

func scanPeriodicRun(row interface{ Scan(...any) error }) (*periodicRunRecord, error) {
	var rec periodicRunRecord
	var runnerJobID, verifyJobID, pageID, pageNum, covVerified, finishedAt sql.NullInt64
	var pageCat string
	var startedAt int64
	if err := row.Scan(
		&rec.ID, &rec.ProjectID, &rec.OwnerUserID, &rec.ProjectKey, &rec.Cadence, &rec.PeriodKey, &rec.TriggerKind, &rec.Status, &rec.Model,
		&runnerJobID, &verifyJobID, &pageID, &pageCat, &pageNum, &rec.ServerWide,
		&rec.SnapshotJSON, &rec.DeltasJSON, &rec.ReportText, &rec.ReportJSON, &rec.VerificationJSON,
		&rec.FindingsCount, &rec.FiledIssuesJSON, &rec.FiledRequestsJSON, &covVerified,
		&rec.Error, &startedAt, &finishedAt,
	); err != nil {
		return nil, err
	}
	rec.RunnerJobID = ptrInt(runnerJobID)
	rec.VerifyJobID = ptrInt(verifyJobID)
	rec.PageID = ptrInt(pageID)
	rec.PageCode = pageCode(pageCat, pageNum)
	rec.CoverageVerified = nullIntToBoolPtr(covVerified)
	rec.StartedAt = msTime(startedAt)
	rec.FinishedAt = ptrTime(finishedAt)
	return &rec, nil
}

func (s *Service) periodicRunRow(ctx context.Context, runID int64) (*periodicRunRecord, error) {
	rec, err := scanPeriodicRun(s.db.R.QueryRowContext(ctx, periodicRunSelect(true)+` WHERE r.id = ?`, runID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notFound("periodic review run")
	}
	return rec, err
}

// reviewInputs is what a reviewer is given of the run: its stored snapshot and
// delta. Without a readable snapshot there is nothing to review.
func (r *periodicRunRecord) reviewInputs() (periodicreview.Snapshot, periodicreview.Delta, error) {
	snap := unmarshalSnapshot(r.SnapshotJSON)
	if snap == nil {
		return periodicreview.Snapshot{}, periodicreview.Delta{}, errors.New("the run's stored health snapshot can't be read")
	}
	snap.ServerWide = r.ServerWide
	var delta periodicreview.Delta
	if d := unmarshalDelta(r.DeltasJSON); d != nil {
		delta = *d
	}
	return *snap, delta, nil
}

// periodicWithheldNote stands in for what a non-admin isn't told of a server-wide run.
const periodicWithheldNote = "Details are shown to instance admins only: this review used server-wide telemetry."

// visibleTo is what actor may see of the run, and whether anything was
// withheld. A run collected with server-wide telemetry is for admins: its
// snapshot, its delta, the reviewer's text, the failure's, and any count taken
// from them may carry that telemetry. So a non-admin's copy is built from the
// fields listed here, which say only that the run happened; a field added to
// the record is withheld until it is listed. Such a run never gets a project
// page (finishPrimaryReview). A run collected without that telemetry holds
// only project-scoped data (its baseline is stripped before the delta is
// taken, latestPeriodicSnapshot), and is shown as it is.
func (r *periodicRunRecord) visibleTo(actor *Actor) (*periodicRunRecord, bool) {
	if !r.ServerWide || actor.IsAdmin() {
		return r, false
	}
	seen := &periodicRunRecord{
		ID: r.ID, ProjectID: r.ProjectID, ProjectKey: r.ProjectKey,
		Cadence: r.Cadence, PeriodKey: r.PeriodKey, TriggerKind: r.TriggerKind,
		Status: r.Status, Model: r.Model, RunnerJobID: r.RunnerJobID, VerifyJobID: r.VerifyJobID,
		ServerWide: r.ServerWide, StartedAt: r.StartedAt, FinishedAt: r.FinishedAt,
	}
	if r.Error != "" {
		seen.Error = periodicWithheldNote
	}
	return seen, true
}

func (r *periodicRunRecord) toPublic(actor *Actor) *PeriodicReviewRun {
	r, withheld := r.visibleTo(actor)
	return &PeriodicReviewRun{
		ID:               r.ID,
		ProjectKey:       r.ProjectKey,
		Cadence:          r.Cadence,
		PeriodKey:        r.PeriodKey,
		TriggerKind:      r.TriggerKind,
		Status:           r.Status,
		Model:            r.Model,
		RunnerJobID:      r.RunnerJobID,
		VerifyJobID:      r.VerifyJobID,
		PageID:           r.PageID,
		PageCode:         r.PageCode,
		Snapshot:         unmarshalSnapshot(r.SnapshotJSON),
		Delta:            unmarshalDelta(r.DeltasJSON),
		Report:           unmarshalReviewReport(r.ReportJSON),
		ReportText:       r.ReportText,
		ReportWithheld:   withheld,
		Verification:     unmarshalVerificationReport(r.VerificationJSON),
		FindingsCount:    r.FindingsCount,
		FiledIssues:      unmarshalFiledItems(r.FiledIssuesJSON),
		FiledRequests:    unmarshalFiledItems(r.FiledRequestsJSON),
		CoverageVerified: r.CoverageVerified,
		Error:            r.Error,
		StartedAt:        r.StartedAt,
		FinishedAt:       r.FinishedAt,
	}
}

func (r *periodicRunRecord) toSummary(actor *Actor) PeriodicReviewRunSummary {
	r, withheld := r.visibleTo(actor)
	item := PeriodicReviewRunSummary{
		ID:               r.ID,
		ProjectKey:       r.ProjectKey,
		Cadence:          r.Cadence,
		PeriodKey:        r.PeriodKey,
		TriggerKind:      r.TriggerKind,
		Status:           r.Status,
		Model:            r.Model,
		PageID:           r.PageID,
		PageCode:         r.PageCode,
		FindingsCount:    r.FindingsCount,
		FiledIssues:      unmarshalFiledItems(r.FiledIssuesJSON),
		FiledRequests:    unmarshalFiledItems(r.FiledRequestsJSON),
		CoverageVerified: r.CoverageVerified,
		ReportWithheld:   withheld,
		Error:            r.Error,
		StartedAt:        r.StartedAt,
		FinishedAt:       r.FinishedAt,
	}
	if rep := unmarshalReviewReport(r.ReportJSON); rep != nil {
		item.Summary = rep.Summary
	}
	if vr := unmarshalVerificationReport(r.VerificationJSON); vr != nil {
		pct := vr.CoveragePct
		item.CoveragePct = &pct
		item.CoverageChecked = vr.CheckedCount
		item.CoverageTotal = len(vr.Checks)
	}
	return item
}

func (s *Service) periodicReviewRepoURL(ctx context.Context, projectID int64, configuredRepo string) string {
	configuredRepo = strings.TrimSpace(configuredRepo)
	if configuredRepo != "" && validCloneURL(configuredRepo) {
		return configuredRepo
	}
	repos, err := s.projectRepoList(ctx, projectID)
	if err != nil || len(repos) == 0 {
		return ""
	}
	if configuredRepo != "" {
		for i := range repos {
			if strings.EqualFold(repos[i].Repo, configuredRepo) {
				return repos[i].cloneURL()
			}
		}
	}
	return repos[0].cloneURL()
}

func (s *Service) isValidPeriodicReviewOwner(ctx context.Context, projectID, userID int64) (bool, error) {
	if userID <= 0 {
		return false, nil
	}
	u, err := s.userByID(ctx, s.db.R, userID)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if u == nil || u.Disabled {
		return false, nil
	}
	if u.IsAdmin {
		return true, nil
	}
	var role string
	err = s.db.R.QueryRowContext(ctx, `
		SELECT role FROM project_members
		WHERE project_id = ? AND user_id = ?`,
		projectID, userID,
	).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return role == "owner", nil
}

// resolvePeriodicReviewOwner is whose runners a review may use: the person who
// last saved the config, while they can still own it; 0 (gateway only) otherwise.
// It never falls back to another owner, whose machine would then run prompts
// someone else wrote.
func (s *Service) resolvePeriodicReviewOwner(ctx context.Context, projectID, storedOwnerID int64) (int64, error) {
	valid, err := s.isValidPeriodicReviewOwner(ctx, projectID, storedOwnerID)
	if err != nil || !valid {
		return 0, err
	}
	return storedOwnerID, nil
}

func (s *Service) periodicRunOwner(ctx context.Context, projectID int64) (int64, error) {
	_, storedOwnerID, _, _, err := s.loadPeriodicReviewConfig(ctx, projectID)
	if err != nil {
		return 0, err
	}
	return s.resolvePeriodicReviewOwner(ctx, projectID, storedOwnerID)
}

func (s *Service) userIsAdmin(ctx context.Context, userID int64) (bool, error) {
	if userID == 0 {
		return false, nil
	}
	u, err := s.userByID(ctx, s.db.R, userID)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return u != nil && u.IsAdmin && !u.Disabled, nil
}

func (s *Service) projectHasOnlyAdmins(ctx context.Context, projectID int64) (bool, error) {
	var n int
	err := s.db.R.QueryRowContext(ctx, `
		SELECT count(*)
		FROM project_members pm
		JOIN users u ON u.id = pm.user_id
		WHERE pm.project_id = ? AND u.is_admin = 0 AND u.disabled = 0`,
		projectID,
	).Scan(&n)
	if err != nil {
		return false, err
	}
	return n == 0, nil
}

// marshalPeriodicAgentJob is the input of one of a run's jobs. serverWide: the
// run was collected with server-wide telemetry, so the job's session, whose last
// message is the report or quotes it, isn't reported to the project.
func marshalPeriodicAgentJob(m periodicreview.ModelChoice, prompt, repoURL, schema, permission string, tokenReadOnly, serverWide bool) (json.RawMessage, error) {
	in := AgentJob{
		CLI:           m.CLI,
		Model:         m.Model,
		Effort:        m.Effort,
		Prompt:        prompt,
		Repo:          repoURL,
		Permission:    permission,
		TokenReadOnly: tokenReadOnly,
		Unreported:    serverWide,
		JSONSchema:    schema,
	}
	if permission == AgentRead {
		in.ReadOnly = true
		in.TokenReadOnly = false
	}
	b, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(b), nil
}

// pinnedPeriodicRunOwner keeps every job of a periodic review run (primary,
// fallback, verify) on the user who owned the run at creation time (WP-2388),
// rather than re-reading the config's current saver if someone edits settings
// while the run is in flight.
func (s *Service) pinnedPeriodicRunOwner(ctx context.Context, rec *periodicRunRecord, storedOwnerID int64) (int64, error) {
	if rec == nil {
		return 0, nil
	}
	if rec.OwnerUserID > 0 {
		return s.resolvePeriodicReviewOwner(ctx, rec.ProjectID, rec.OwnerUserID)
	}
	return s.resolvePeriodicReviewOwner(ctx, rec.ProjectID, storedOwnerID)
}

type quietTriageResult struct {
	answered bool // a model gave a verdict
	escalate bool
	reason   string
	signals  []string
	model    string
	status   string // "ok", "finding" or "skipped"
	summary  string
}

// runQuietTriage runs an optional cheap/free gateway model over a
// deterministically clean snapshot to check for subtle out-of-scope anomalies.
// Strictly guarantees zero paid quota burn: prefers the LLM gateway's free
// route with surplus paid="never" routing, and for direct providers accepts
// only verifiably free models (never trusting ai_tasks' primary Paid=false
// default). Errors or unavailable free models stay quiet and are recorded on
// the quiet run for observability. It waits until ctx ends: the caller sets the
// deadline.
func (s *Service) runQuietTriage(ctx context.Context, projectKey, cadence string, snap periodicreview.Snapshot, delta periodicreview.Delta) quietTriageResult {
	if s.LLM == nil {
		return quietTriageResult{status: "skipped", summary: "free triage skipped: no LLM gateway configured"}
	}
	freeChain, useSurplus := s.freeGatewayChain(ctx, "automation", "review")
	if len(freeChain) == 0 {
		s.log.InfoContext(ctx, "quiet periodic review free triage skipped: no free model configured", "project", projectKey, "cadence", cadence)
		return quietTriageResult{status: "skipped", summary: "free triage skipped: no verifiably free model configured"}
	}
	loadPeriodicReviewSchemas()
	tctx := ctx
	if useSurplus {
		tctx = withGatewayRouting(ctx, surplusRouting("wp-triage-"+projectKey))
	}

	var dec periodicreview.TriageDecision
	prompt := periodicreview.BuildQuietTriagePrompt(projectKey, cadence, snap, delta)
	modelName, err := s.runAIWith(tctx, "periodic_triage", freeChain,
		"You are a conservative free-tier health triage gate. Escalate ONLY on concrete out-of-scope anomalies. Return valid JSON matching the schema.",
		prompt, periodicTriageSchema, &dec)
	if err != nil {
		s.log.InfoContext(ctx, "quiet periodic review free triage failed; staying quiet", "project", projectKey, "cadence", cadence, "err", err)
		return quietTriageResult{
			status:  "skipped",
			summary: "free triage failed; stayed quiet: " + excerpt(err.Error(), 120),
		}
	}
	if dec.Escalate && strings.TrimSpace(dec.Reason) != "" {
		return quietTriageResult{
			answered: true,
			escalate: true,
			reason:   strings.TrimSpace(dec.Reason),
			signals:  dec.Signals,
			model:    modelName,
			status:   "finding",
			summary:  fmt.Sprintf("free triage (%s) escalated: %s", cmp(modelName, "free"), excerpt(dec.Reason, 120)),
		}
	}
	note := strings.TrimSpace(dec.Reason)
	if note == "" {
		note = "no out-of-scope anomalies"
	}
	return quietTriageResult{
		answered: true,
		model:    modelName,
		status:   "ok",
		summary:  fmt.Sprintf("free triage (%s): clean — %s", cmp(modelName, "free"), excerpt(note, 120)),
	}
}

// isVerifiablyFreeModel reports whether a provider/model pair is known to be
// free without relying on ChainModel.Paid (since ai_tasks stores no paid column
// for its primary model).
func isVerifiablyFreeModel(providerKind, model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" {
		return false
	}
	if providerKind == "ollama" {
		return true
	}
	if m == gatewayFreeRoute || strings.HasPrefix(m, "free/") || strings.HasSuffix(m, ":free") || strings.HasSuffix(m, "-free") {
		return true
	}
	if providerKind == "opencode" {
		for _, def := range defaultReviewModels {
			prefix, _, hasStar := strings.Cut(strings.ToLower(def), "*")
			if (!hasStar && m == prefix) || (hasStar && strings.HasPrefix(m, prefix)) {
				return true
			}
		}
		return m == "opencode/big-pickle" || m == "big-pickle"
	}
	return false
}

func (s *Service) freeGatewayChain(ctx context.Context, tasks ...string) ([]ChainModel, bool) {
	// Prefer a gateway that supports routes + routing with paid="never" surplus
	// routing, which guarantees zero paid spend regardless of task config.
	if gwID := s.gatewayWith(ctx, GatewayRoutes, GatewayRouting); gwID != 0 {
		return []ChainModel{{ProviderID: gwID, Model: gatewayFreeRoute}}, true
	}
	for _, task := range tasks {
		chain, err := s.taskChain(ctx, task)
		if err != nil || len(chain) == 0 {
			continue
		}
		var free []ChainModel
		for _, cm := range chain {
			if cm.Paid || cm.CLI != "" || strings.TrimSpace(cm.Model) == "" {
				continue
			}
			p, perr := s.aiProvider(ctx, cm.ProviderID)
			if perr != nil || !isVerifiablyFreeModel(p.Kind, cm.Model) {
				continue
			}
			free = append(free, cm)
		}
		if len(free) > 0 {
			return free, false
		}
	}
	return nil, false
}

func isEmptyStructuredJSON(raw json.RawMessage) bool {
	b := bytes.TrimSpace(raw)
	if len(b) == 0 || string(b) == "null" {
		return true
	}
	if b[0] == '"' {
		var s string
		return json.Unmarshal(b, &s) == nil && strings.TrimSpace(s) == ""
	}
	return false
}

func extractStepJobAnswer(result map[string]any) (string, json.RawMessage) {
	if result == nil {
		return "", nil
	}
	answer := anyString(result["answer"])
	var structured json.RawMessage
	if raw, ok := result["structured"]; ok && raw != nil {
		if b, err := json.Marshal(raw); err == nil {
			structured = b
		}
	}
	return answer, structured
}

func nextManualPeriodKey(ctx context.Context, q queryer, projectID int64, cadence string, nowMS int64) (string, error) {
	base := fmt.Sprintf("manual-%d", nowMS)
	cand := base
	for i := 2; i < 1000; i++ {
		var exists int
		if err := q.QueryRowContext(ctx, `
			SELECT count(*) FROM periodic_review_runs
			WHERE project_id = ? AND cadence = ? AND period_key = ?`,
			projectID, cadence, cand,
		).Scan(&exists); err != nil {
			return "", err
		}
		if exists == 0 {
			return cand, nil
		}
		cand = fmt.Sprintf("%s-%d", base, i)
	}
	return fmt.Sprintf("%s-%d", base, nowMS), nil
}

func periodicReviewPageActor(model string) *Actor {
	a := SystemActor()
	if m := strings.TrimSpace(model); m != "" {
		a.Agent = m
	} else {
		a.Agent = "periodic-review"
	}
	return a
}

func periodicWindowDays(cadence string) int {
	switch cadence {
	case periodicreview.CadenceMonthly:
		return 30
	case periodicreview.CadenceWeekly:
		return 7
	default:
		return 1
	}
}

func isPeriodicRunTerminal(status string) bool {
	switch status {
	case periodicreview.StatusDone, periodicreview.StatusQuiet, periodicreview.StatusFailed, periodicreview.StatusCancelled:
		return true
	default:
		return false
	}
}

func titleCadence(cadence string) string {
	switch cadence {
	case periodicreview.CadenceDaily:
		return "Daily"
	case periodicreview.CadenceWeekly:
		return "Weekly"
	case periodicreview.CadenceMonthly:
		return "Monthly"
	default:
		return cadence
	}
}

func nullIntToBoolPtr(v sql.NullInt64) *bool {
	if !v.Valid {
		return nil
	}
	b := v.Int64 != 0
	return &b
}

func unmarshalSnapshot(raw string) *periodicreview.Snapshot {
	if strings.TrimSpace(raw) == "" || strings.TrimSpace(raw) == "{}" {
		return nil
	}
	var v periodicreview.Snapshot
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return nil
	}
	return &v
}

func unmarshalDelta(raw string) *periodicreview.Delta {
	if strings.TrimSpace(raw) == "" || strings.TrimSpace(raw) == "{}" {
		return nil
	}
	var v periodicreview.Delta
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return nil
	}
	return &v
}

func unmarshalReviewReport(raw string) *periodicreview.ReviewReport {
	if strings.TrimSpace(raw) == "" || strings.TrimSpace(raw) == "{}" {
		return nil
	}
	var v periodicreview.ReviewReport
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return nil
	}
	if v.Summary == "" && v.OverallStatus == "" && len(v.Findings) == 0 && len(v.CheckResults) == 0 {
		return nil
	}
	return &v
}

func unmarshalVerificationReport(raw string) *periodicreview.VerificationReport {
	if strings.TrimSpace(raw) == "" || strings.TrimSpace(raw) == "{}" {
		return nil
	}
	var v periodicreview.VerificationReport
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return nil
	}
	if v.Summary == "" && len(v.Checks) == 0 {
		return nil
	}
	if v.Checks == nil {
		v.Checks = []periodicreview.CheckVerification{}
	}
	return &v
}

func unmarshalFiledItems(raw string) []periodicreview.FiledItem {
	out := []periodicreview.FiledItem{}
	if strings.TrimSpace(raw) == "" || strings.TrimSpace(raw) == "[]" {
		return out
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil || out == nil {
		return []periodicreview.FiledItem{}
	}
	return out
}

func renderPeriodicReviewPageBody(
	rec *periodicRunRecord,
	rep periodicreview.ReviewReport,
	snap *periodicreview.Snapshot,
	delta *periodicreview.Delta,
) string {
	var b strings.Builder
	fmt.Fprintf(&b, "**Project:** %s | **Cadence:** %s | **Period:** `%s` | **Model:** `%s` | **Status:** `%s`\n\n",
		rec.ProjectKey, rec.Cadence, rec.PeriodKey, cmp(rec.Model, "unknown"), cmp(rep.OverallStatus, "healthy"))

	b.WriteString("## Executive Summary\n\n")
	b.WriteString(cmp(rep.Summary, "No summary returned.") + "\n")

	if len(rep.Findings) > 0 {
		b.WriteString("\n## Findings\n\n")
		for i, f := range rep.Findings {
			fmt.Fprintf(&b, "%d. **[%s]** `%s` — %s *(confidence: %s, recurrence: %s)*\n",
				i+1, strings.ToUpper(f.Severity), f.CheckID, f.Title, f.Confidence, f.Recurrence)
			if f.Summary != "" {
				fmt.Fprintf(&b, "   - %s\n", f.Summary)
			}
			if f.Evidence != "" {
				fmt.Fprintf(&b, "   - Evidence: %s\n", f.Evidence)
			}
			if f.RecommendedAction != "" {
				fmt.Fprintf(&b, "   - Recommended action: %s\n", f.RecommendedAction)
			}
			if f.FiledKey != "" {
				fmt.Fprintf(&b, "   - Filed: `%s`\n", f.FiledKey)
			}
		}
	}

	if len(rep.CheckResults) > 0 {
		b.WriteString("\n## Check Results\n\n")
		b.WriteString("| Check | Status | Findings | Summary |\n")
		b.WriteString("| --- | --- | ---: | --- |\n")
		for _, cr := range rep.CheckResults {
			fmt.Fprintf(&b, "| `%s` | %s | %d | %s |\n",
				cr.CheckID, cr.Status, cr.FindingCount, strings.ReplaceAll(cr.Summary, "|", "\\|"))
		}
	}

	if len(rep.FiledItems) > 0 {
		b.WriteString("\n## Filed Tasks & Requests\n\n")
		for _, fi := range rep.FiledItems {
			fmt.Fprintf(&b, "- [%s] `%s` — %s", fi.Kind, fi.Key, fi.Title)
			if fi.Reason != "" {
				fmt.Fprintf(&b, " (%s)", fi.Reason)
			}
			b.WriteByte('\n')
		}
	}

	if len(rep.AutoFixes) > 0 {
		b.WriteString("\n## Automatic Fixes\n\n")
		for _, fx := range rep.AutoFixes {
			fmt.Fprintf(&b, "- [%s] %s `%s`", fx.Outcome, fx.Action, fx.Target)
			if fx.Detail != "" {
				fmt.Fprintf(&b, " — %s", fx.Detail)
			}
			b.WriteByte('\n')
		}
	}

	if len(rep.CreativeObservations) > 0 {
		b.WriteString("\n## Additional Observations\n\n")
		for _, obs := range rep.CreativeObservations {
			fmt.Fprintf(&b, "- %s\n", obs)
		}
	}

	if len(rep.DeterministicGraduations) > 0 {
		b.WriteString("\n## Candidates to Graduate to Deterministic Checks\n\n")
		for _, dg := range rep.DeterministicGraduations {
			fmt.Fprintf(&b, "- **%s**: %s\n", dg.Title, dg.Description)
		}
	}

	if snap != nil {
		var pageDelta periodicreview.Delta
		if delta != nil {
			pageDelta = *delta
		}
		b.WriteString("\n## Deterministic Health Snapshot\n\n")
		// A project page is readable by any member, now or later: only a run
		// collected without server-wide telemetry gets one
		// (finishPrimaryReview), so its snapshot and delta are project-scoped.
		b.WriteString("_Project-scoped telemetry shown below. Instance admins can inspect full host/server telemetry via `wp report health`._\n\n")
		b.WriteString(periodicreview.FormatSnapshotMarkdown(*snap, pageDelta))
	}

	return b.String()
}

func renderVerificationMarkdown(v periodicreview.VerificationReport) string {
	var b strings.Builder
	b.WriteString("## Coverage Verification\n\n")
	fmt.Fprintf(&b, "- **All checks verified:** %t (%.1f%% — verified=%d, partial=%d, missed=%d)\n",
		v.AllChecked, v.CoveragePct, v.CheckedCount, v.PartialCount, v.MissedCount)
	if v.Summary != "" {
		fmt.Fprintf(&b, "- **Summary:** %s\n", v.Summary)
	}
	if len(v.Checks) > 0 {
		b.WriteString("\n| Check | Verdict | Evidence |\n")
		b.WriteString("| --- | --- | --- |\n")
		for _, ch := range v.Checks {
			fmt.Fprintf(&b, "| `%s` | %s | %s |\n",
				ch.CheckID, ch.Status, strings.ReplaceAll(ch.Evidence, "|", "\\|"))
		}
	}
	return b.String()
}

// runPeriodicFallbackAI invokes the first configured model chain from
// chainTasks while attributing ai_calls telemetry to task (e.g.
// "periodic_review" or "periodic_verify") instead of conflating calls under
// "automation" or PR "verify_review".
func (s *Service) runPeriodicFallbackAI(ctx context.Context, task string, chainTasks []string, system, prompt string, schema map[string]any, out any) (string, error) {
	var lastErr error
	for i, ct := range chainTasks {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		chain, err := s.taskChain(ctx, ct)
		if err != nil {
			lastErr = err
			continue
		}
		if len(chain) == 0 {
			continue
		}
		model, err := s.runAIWith(ctx, task, chain, system, prompt, schema, out)
		if err == nil {
			return model, nil
		}
		lastErr = err
		if i+1 < len(chainTasks) && ctx.Err() == nil {
			s.log.WarnContext(ctx, "periodic fallback chain failed; trying next task chain", "task", task, "failed_chain", ct, "next_chain", chainTasks[i+1], "err", err)
		}
	}
	if lastErr != nil {
		return "", lastErr
	}
	// task is only the telemetry label: name the tasks an admin can set up.
	labels := make([]string, 0, len(chainTasks))
	for _, ct := range chainTasks {
		t, _ := aiTaskByName(ct)
		labels = append(labels, strconv.Quote(t.Label))
	}
	return "", invalid("no AI model is set up for %s; an admin can choose one under Admin → AI", strings.Join(labels, " or "))
}
