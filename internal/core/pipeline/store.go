package pipeline

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
)

// RoleChecker is supplied by package core to avoid circular domain dependencies
// while enforcing project role access checks on every Service method (WP-ADR151).
type RoleChecker struct {
	ProjectIDByKey func(ctx context.Context, key string) (int64, error)
	RequireRead    func(ctx context.Context, actor *kernel.Actor, projectID int64) error
	RequireOwner   func(ctx context.Context, actor *kernel.Actor, projectID int64) error
	// RequireEdit gates custom pre-task command text; unset, nobody reads it
	// through GetPipeline.
	RequireEdit func(ctx context.Context, actor *kernel.Actor, projectID int64) error
}

// Store provides low-level persistence for quality pipeline configuration and
// server-derived check efficacy runs. Held unexported on core.Service.
type Store struct {
	k *kernel.Kernel
}

// Service is the actor-checked domain facade embedded in core.Service (WP-ADR151).
type Service struct {
	st    *Store
	roles RoleChecker
}

// New constructs the pipeline Store and actor-checked Service.
func New(k *kernel.Kernel, roles RoleChecker) (*Store, *Service) {
	st := &Store{k: k}
	return st, &Service{st: st, roles: roles}
}

// --- Actor-checked Service methods ---

// PipelineCatalog returns the built-in quality check catalog.
func (s *Service) PipelineCatalog(_ context.Context, actor *kernel.Actor) ([]CheckMeta, error) {
	if actor == nil || actor.User == nil {
		return nil, kernel.ErrUnauthorized
	}
	return KnownChecks(), nil
}

// GetUserPipelineDefaults returns the signed-in user's account-wide opt-in
// defaults that apply to all of their projects and repos unless overridden.
func (s *Service) GetUserPipelineDefaults(ctx context.Context, actor *kernel.Actor) (*UserDefaults, error) {
	if actor == nil || actor.User == nil {
		return nil, kernel.ErrUnauthorized
	}
	return s.st.GetUserDefaults(ctx, actor.ID())
}

// SaveUserPipelineDefaults updates the signed-in user's account-wide defaults.
// Requires direct human action (not an agent shell or token) and supports CAS
// versioning via ExpectedVersion.
func (s *Service) SaveUserPipelineDefaults(ctx context.Context, actor *kernel.Actor, in SaveUserDefaultsInput) (*UserDefaults, error) {
	if actor == nil || actor.User == nil {
		return nil, kernel.ErrUnauthorized
	}
	if err := actor.RequirePersonDirect("changing quality pipeline defaults"); err != nil {
		return nil, err
	}
	return s.st.SaveUserDefaults(ctx, actor, in)
}

// GetPipeline resolves the 3-tier quality pipeline for a project (and optional
// repo) from SystemDefaults -> UserDefaults(actor) -> ProjectOverride -> RepoOverride.
func (s *Service) GetPipeline(ctx context.Context, actor *kernel.Actor, projectKey, repo string) (*ResolvedPipeline, error) {
	if actor == nil || actor.User == nil {
		return nil, kernel.ErrUnauthorized
	}
	pid, err := s.roles.ProjectIDByKey(ctx, projectKey)
	if err != nil {
		return nil, err
	}
	if err := s.roles.RequireRead(ctx, actor, pid); err != nil {
		return nil, err
	}
	res, err := s.st.Resolve(ctx, actor.ID(), pid, repo)
	if err != nil {
		return nil, err
	}
	if s.roles.RequireEdit == nil || s.roles.RequireEdit(ctx, actor, pid) != nil {
		redactCustomCommands(res)
	}
	return res, nil
}

// redactCustomCommands blanks custom pre-task command text, which may hold
// internal paths or hosts, for a caller who may only read (audit 2557.1). The
// digests stay.
func redactCustomCommands(res *ResolvedPipeline) {
	for i := range res.Effective.PreTask {
		res.Effective.PreTask[i].Command = ""
	}
	for _, cmds := range [][]CustomPreTaskCommand{res.ProjectOverride.CustomPreTask, res.RepoOverride.CustomPreTask} {
		for i := range cmds {
			cmds[i].Command = ""
		}
	}
}

// SavePipeline saves a sparse override at project scope (repo == "") or
// per-repo scope (repo != "") with CAS version checking and direct-human auth.
func (s *Service) SavePipeline(ctx context.Context, actor *kernel.Actor, projectKey, repo string, in SaveOverrideInput) (*ResolvedPipeline, error) {
	if actor == nil || actor.User == nil {
		return nil, kernel.ErrUnauthorized
	}
	if err := actor.RequirePersonDirect("changing quality pipeline settings"); err != nil {
		return nil, err
	}
	pid, err := s.roles.ProjectIDByKey(ctx, projectKey)
	if err != nil {
		return nil, err
	}
	if err := s.roles.RequireOwner(ctx, actor, pid); err != nil {
		return nil, err
	}
	if err := s.st.SaveOverride(ctx, actor, pid, repo, in); err != nil {
		return nil, err
	}
	return s.st.Resolve(ctx, actor.ID(), pid, repo)
}

// ResetPipeline removes the sparse override for the specified scope only
// (repo != "" deletes only that repo's override; repo == "" deletes only the
// project override, leaving individual repo overrides intact). With
// expectedVersion it is compare-and-swap like a save: an override saved since
// the caller read it is a conflict, not silently erased.
func (s *Service) ResetPipeline(ctx context.Context, actor *kernel.Actor, projectKey, repo string, expectedVersion *int) (*ResolvedPipeline, error) {
	if actor == nil || actor.User == nil {
		return nil, kernel.ErrUnauthorized
	}
	if err := actor.RequirePersonDirect("resetting quality pipeline settings"); err != nil {
		return nil, err
	}
	pid, err := s.roles.ProjectIDByKey(ctx, projectKey)
	if err != nil {
		return nil, err
	}
	if err := s.roles.RequireOwner(ctx, actor, pid); err != nil {
		return nil, err
	}
	if err := s.st.ResetOverride(ctx, actor, pid, repo, expectedVersion); err != nil {
		return nil, err
	}
	return s.st.Resolve(ctx, actor.ID(), pid, repo)
}

// ListCheckRuns returns recent server-derived check runs for a project.
func (s *Service) ListCheckRuns(ctx context.Context, actor *kernel.Actor, projectKey string, issueID int64, phase, checkName string, limit int) ([]CheckRunRecord, error) {
	return s.ListCheckRunsFiltered(ctx, actor, projectKey, ListCheckRunsFilter{
		IssueID:   issueID,
		Phase:     phase,
		CheckName: checkName,
		Limit:     limit,
	})
}

// ListCheckRunsFiltered returns server-derived check runs filtered server-side
// by issue, repo, phase, category, check name, verdict, model slice, time
// window, and free-text query (WP-2078).
func (s *Service) ListCheckRunsFiltered(ctx context.Context, actor *kernel.Actor, projectKey string, f ListCheckRunsFilter) ([]CheckRunRecord, error) {
	if actor == nil || actor.User == nil {
		return nil, kernel.ErrUnauthorized
	}
	pid, err := s.roles.ProjectIDByKey(ctx, projectKey)
	if err != nil {
		return nil, err
	}
	if err := s.roles.RequireRead(ctx, actor, pid); err != nil {
		return nil, err
	}
	return s.st.ListCheckRunsFiltered(ctx, pid, f)
}

// PipelineEfficacy returns server-derived check precision, cost, latency,
// Bayesian priors, and active efficacy alarms for a project (or one repo).
func (s *Service) PipelineEfficacy(ctx context.Context, actor *kernel.Actor, projectKey, repo string, days int) (*EfficacyReport, error) {
	if actor == nil || actor.User == nil {
		return nil, kernel.ErrUnauthorized
	}
	pid, err := s.roles.ProjectIDByKey(ctx, projectKey)
	if err != nil {
		return nil, err
	}
	if err := s.roles.RequireRead(ctx, actor, pid); err != nil {
		return nil, err
	}
	return s.st.Efficacy(ctx, pid, repo, days)
}

// --- Store persistence ---

// GetUserDefaults reads a user's account-wide defaults (zero-value if unset).
func (st *Store) GetUserDefaults(ctx context.Context, userID int64) (*UserDefaults, error) {
	out := &UserDefaults{UserID: userID}
	if userID <= 0 {
		return out, nil
	}
	var expanded int
	var raw string
	var ver int
	var updatedMS int64
	err := st.k.DB.R.QueryRowContext(ctx,
		`SELECT expanded_checks, overrides_json, version, updated_at FROM user_pipeline_defaults WHERE user_id = ?`,
		userID).Scan(&expanded, &raw, &ver, &updatedMS)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	out.ExpandedChecks = expanded != 0
	out.Version = ver
	if updatedMS > 0 {
		ts := time.UnixMilli(updatedMS).UTC()
		out.UpdatedAt = &ts
	}
	if raw != "" && raw != "{}" {
		if err := json.Unmarshal([]byte(raw), &out.Overrides); err != nil {
			return nil, fmt.Errorf("decode user pipeline defaults: %w", err)
		}
		out.Overrides.ExpandedChecks = nil
	}
	return out, nil
}

// SaveUserDefaults writes a user's account-wide defaults with optional CAS.
func (st *Store) SaveUserDefaults(ctx context.Context, actor *kernel.Actor, in SaveUserDefaultsInput) (*UserDefaults, error) {
	if in.Overrides != nil {
		if err := ValidateUserOverride(*in.Overrides); err != nil {
			return nil, err
		}
	}
	now := st.k.NowMS()
	userID := actor.ID()
	err := st.k.Write(ctx, actor, func(t *kernel.Tx) error {
		var curExpanded int
		var curRaw string
		var curVer int
		err := t.QueryRowContext(ctx,
			`SELECT expanded_checks, overrides_json, version FROM user_pipeline_defaults WHERE user_id = ?`,
			userID).Scan(&curExpanded, &curRaw, &curVer)
		exists := true
		if errors.Is(err, sql.ErrNoRows) {
			exists = false
			curVer = 0
		} else if err != nil {
			return err
		}
		if in.ExpectedVersion != nil && *in.ExpectedVersion != curVer {
			return fmt.Errorf("user pipeline defaults changed concurrently (expected v%d, current v%d): %w",
				*in.ExpectedVersion, curVer, kernel.ErrConflict)
		}

		nextExpanded := curExpanded != 0
		if in.ExpandedChecks != nil {
			nextExpanded = *in.ExpandedChecks
		}
		var nextOv ConfigOverride
		if curRaw != "" && curRaw != "{}" {
			if err := json.Unmarshal([]byte(curRaw), &nextOv); err != nil {
				return fmt.Errorf("decode existing user pipeline defaults: %w", err)
			}
		}
		if in.Overrides != nil {
			nextOv = CleanOverride(*in.Overrides)
		}
		// Keep expanded_checks column as the single source of truth for user defaults.
		nextOv.ExpandedChecks = nil
		ovBytes, err := json.Marshal(nextOv)
		if err != nil {
			return err
		}
		expInt := 0
		if nextExpanded {
			expInt = 1
		}
		nextVer := curVer + 1
		if !exists {
			if _, err := t.ExecContext(ctx,
				`INSERT INTO user_pipeline_defaults(user_id, expanded_checks, overrides_json, version, updated_at) VALUES (?, ?, ?, ?, ?)`,
				userID, expInt, string(ovBytes), nextVer, now); err != nil {
				return err
			}
		} else {
			if _, err := t.ExecContext(ctx,
				`UPDATE user_pipeline_defaults SET expanded_checks = ?, overrides_json = ?, version = ?, updated_at = ? WHERE user_id = ?`,
				expInt, string(ovBytes), nextVer, now, userID); err != nil {
				return err
			}
		}
		t.Emit(&kernel.Event{
			Kind:   "pipeline.user_defaults",
			UserID: userID,
			Field:  "expanded_checks",
			New:    fmt.Sprintf("%v", nextExpanded),
			Data:   map[string]any{"user_id": userID, "version": nextVer},
		})
		t.Audit(kernel.AuditEntry{Action: "pipeline.defaults", Category: kernel.AuditSettings, TargetType: "user", TargetID: userID,
			Detail: fmt.Sprintf("quality pipeline defaults, which were expanded=%v %s, set to expanded=%v %s",
				curExpanded != 0, cmp.Or(curRaw, "{}"), nextExpanded, ovBytes)})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return st.GetUserDefaults(ctx, userID)
}

// Resolve computes the effective 3-tier pipeline for (userID, projectID, repo).
// Never swallows database errors.
func (st *Store) Resolve(ctx context.Context, userID, projectID int64, repo string) (*ResolvedPipeline, error) {
	normRepo := NormalizeRepo(repo)
	userDef, err := st.GetUserDefaults(ctx, userID)
	if err != nil {
		return nil, err
	}

	projOv, projVer, projUpd, hasProj, err := st.readScopeRow(ctx, projectID, "")
	if err != nil {
		return nil, err
	}
	var repoOv ConfigOverride
	var repoVer int
	var repoUpd *time.Time
	var hasRepo bool
	if normRepo != "" {
		repoOv, repoVer, repoUpd, hasRepo, err = st.readScopeRow(ctx, projectID, normRepo)
		if err != nil {
			return nil, err
		}
	}

	eff, prov := Merge(*userDef, projOv, repoOv)
	repoList, err := st.listRepoOverrides(ctx, projectID)
	if err != nil {
		return nil, err
	}

	source := SourceSystem
	if userDef.ExpandedChecks || !userDef.Overrides.IsEmpty() {
		source = SourceUser
	}
	if hasProj && !projOv.IsEmpty() {
		source = SourceProject
	}
	if normRepo != "" && hasRepo && !repoOv.IsEmpty() {
		source = SourceRepo
	}

	activeVer := projVer
	activeUpd := projUpd
	if normRepo != "" {
		activeVer = repoVer
		activeUpd = repoUpd
	}

	return &ResolvedPipeline{
		ProjectID:            projectID,
		Repo:                 normRepo,
		Source:               source,
		Version:              activeVer,
		Effective:            eff,
		UserDefaults:         *userDef,
		ProjectOverride:      projOv,
		RepoOverride:         repoOv,
		Provenance:           prov,
		RepoOverrides:        repoList,
		Catalog:              KnownChecks(),
		DeterministicCatalog: KnownDeterministicChecks(),
		PreTaskCatalog:       KnownPreTaskBlocks(),
		UpdatedAt:            activeUpd,
	}, nil
}

func (st *Store) readScopeRow(ctx context.Context, projectID int64, normRepo string) (ConfigOverride, int, *time.Time, bool, error) {
	var raw string
	var ver int
	var updatedMS int64
	err := st.k.DB.R.QueryRowContext(ctx,
		`SELECT overrides_json, version, updated_at FROM quality_pipelines WHERE project_id = ? AND repo = ?`,
		projectID, normRepo).Scan(&raw, &ver, &updatedMS)
	if errors.Is(err, sql.ErrNoRows) {
		return ConfigOverride{}, 0, nil, false, nil
	}
	if err != nil {
		return ConfigOverride{}, 0, nil, false, err
	}
	var ov ConfigOverride
	if raw != "" && raw != "{}" {
		if err := json.Unmarshal([]byte(raw), &ov); err != nil {
			return ConfigOverride{}, 0, nil, false, fmt.Errorf("decode quality_pipelines (%d/%s): %w", projectID, normRepo, err)
		}
	}
	var ts *time.Time
	if updatedMS > 0 {
		t := time.UnixMilli(updatedMS).UTC()
		ts = &t
	}
	return ov, ver, ts, true, nil
}

func (st *Store) listRepoOverrides(ctx context.Context, projectID int64) ([]string, error) {
	rows, err := st.k.DB.R.QueryContext(ctx,
		`SELECT repo FROM quality_pipelines WHERE project_id = ? AND repo != '' AND overrides_json != '{}' ORDER BY repo ASC`,
		projectID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []string{}
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SaveOverride persists a validated sparse override for (projectID, repo) using
// compare-and-swap versioning when ExpectedVersion is provided.
func (st *Store) SaveOverride(ctx context.Context, actor *kernel.Actor, projectID int64, repo string, in SaveOverrideInput) error {
	if err := ValidateOverride(in.Overrides); err != nil {
		return err
	}
	normRepo := NormalizeRepo(repo)
	cleaned := CleanOverride(in.Overrides)
	raw, err := json.Marshal(cleaned)
	if err != nil {
		return err
	}
	now := st.k.NowMS()
	var updatedBy any
	if actor != nil && actor.User != nil {
		updatedBy = actor.ID()
	}
	return st.k.Write(ctx, actor, func(t *kernel.Tx) error {
		var curVer int
		var curRaw string
		err := t.QueryRowContext(ctx,
			`SELECT version, overrides_json FROM quality_pipelines WHERE project_id = ? AND repo = ?`,
			projectID, normRepo).Scan(&curVer, &curRaw)
		exists := true
		if errors.Is(err, sql.ErrNoRows) {
			exists = false
			curVer = 0
		} else if err != nil {
			return err
		}
		if in.ExpectedVersion != nil && *in.ExpectedVersion != curVer {
			return fmt.Errorf("pipeline override for %q changed concurrently (expected v%d, current v%d): %w",
				normRepo, *in.ExpectedVersion, curVer, kernel.ErrConflict)
		}

		// Preserve per-command AuthorID for unchanged custom commands so an
		// unrelated save by another owner cannot silently re-authorize a
		// command added by a demoted/disabled owner or one lacking AuthorID
		// (audit 2455.10, 2472.3).
		if len(cleaned.CustomPreTask) > 0 {
			existingByID := map[string]CustomPreTaskCommand{}
			if curRaw != "" && curRaw != "{}" {
				var curOv ConfigOverride
				if json.Unmarshal([]byte(curRaw), &curOv) == nil {
					for _, prev := range curOv.CustomPreTask {
						existingByID[prev.ID] = prev
					}
				}
			}
			var actorID int64
			if actor != nil && actor.User != nil {
				actorID = actor.ID()
			}
			for i := range cleaned.CustomPreTask {
				c := &cleaned.CustomPreTask[i]
				if prev, ok := existingByID[c.ID]; ok &&
					strings.TrimSpace(prev.Command) == c.Command &&
					effectiveCustomPhase(prev.Phase) == effectiveCustomPhase(c.Phase) &&
					(!c.Enabled || prev.Enabled) {
					c.AuthorID = prev.AuthorID
				} else {
					c.AuthorID = actorID
				}
			}
			raw, err = json.Marshal(cleaned)
			if err != nil {
				return err
			}
		}

		nextVer := curVer + 1
		if !exists {
			if _, err := t.ExecContext(ctx,
				`INSERT INTO quality_pipelines(project_id, repo, overrides_json, version, updated_by, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
				projectID, normRepo, string(raw), nextVer, updatedBy, now, now); err != nil {
				return err
			}
		} else {
			if _, err := t.ExecContext(ctx,
				`UPDATE quality_pipelines SET overrides_json = ?, version = ?, updated_by = ?, updated_at = ? WHERE project_id = ? AND repo = ?`,
				string(raw), nextVer, updatedBy, now, projectID, normRepo); err != nil {
				return err
			}
		}
		t.Emit(&kernel.Event{
			Kind:      "pipeline.updated",
			ProjectID: projectID,
			Field:     "overrides",
			New:       normRepo,
			Data:      map[string]any{"repo": normRepo, "version": nextVer},
		})
		auditOverride(t, projectID, normRepo, "pipeline.save", "set to "+string(raw), curRaw)
		return nil
	})
}

// auditOverride records a change to a scope's override in the audit log with
// what it held before, which nothing else keeps (2463.4). The old value comes
// first: the entry's detail is cut short, and the new one is in the table.
func auditOverride(t *kernel.Tx, projectID int64, normRepo, action, what, was string) {
	scope := "the project"
	if normRepo != "" {
		scope = normRepo
	}
	t.Audit(kernel.AuditEntry{Action: action, Category: kernel.AuditSettings, ProjectID: projectID, TargetType: "quality_pipeline",
		Target: cmp.Or(normRepo, "project"), Detail: "quality pipeline override for " + scope + ", which was " + cmp.Or(was, "{}") + ", " + what})
}

// ResetOverride clears the overrides for (projectID, normRepo) while
// monotonically incrementing version so stale clients cannot bypass CAS.
// expectedVersion, when given, must be the scope's current version, as for
// SaveOverride.
func (st *Store) ResetOverride(ctx context.Context, actor *kernel.Actor, projectID int64, repo string, expectedVersion *int) error {
	normRepo := NormalizeRepo(repo)
	now := st.k.NowMS()
	var updatedBy any
	if actor != nil && actor.User != nil {
		updatedBy = actor.ID()
	}
	return st.k.Write(ctx, actor, func(t *kernel.Tx) error {
		var curVer int
		var curRaw string
		err := t.QueryRowContext(ctx,
			`SELECT version, overrides_json FROM quality_pipelines WHERE project_id = ? AND repo = ?`,
			projectID, normRepo).Scan(&curVer, &curRaw)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if expectedVersion != nil && *expectedVersion != curVer {
			return fmt.Errorf("pipeline override for %q changed concurrently (expected v%d, current v%d): %w",
				normRepo, *expectedVersion, curVer, kernel.ErrConflict)
		}
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if _, err := t.ExecContext(ctx,
			`UPDATE quality_pipelines SET overrides_json = '{}', version = version + 1, updated_by = ?, updated_at = ? WHERE project_id = ? AND repo = ?`,
			updatedBy, now, projectID, normRepo); err != nil {
			return err
		}
		if curRaw != "" && curRaw != "{}" {
			auditOverride(t, projectID, normRepo, "pipeline.reset", "reset", curRaw)
		}
		t.Emit(&kernel.Event{
			Kind:      "pipeline.reset",
			ProjectID: projectID,
			Field:     "overrides",
			New:       normRepo,
			Data:      map[string]any{"repo": normRepo},
		})
		return nil
	})
}

// RecordCheckRunTx inserts one server-derived check run inside an existing
// write transaction (e.g. insertHelperRuns). Never called directly by untrusted clients.
func (st *Store) RecordCheckRunTx(ctx context.Context, exec interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}, rec CheckRunRecord) error {
	now := st.k.NowMS()
	if !rec.CreatedAt.IsZero() {
		now = rec.CreatedAt.UnixMilli()
	}
	_, err := exec.ExecContext(ctx, `INSERT INTO quality_check_runs(
		project_id, repo, issue_id, audit_id, helper_run_id, phase, category, check_name, model,
		judge_model, diff_type, verdict, findings_count, confirmed_count, fixed_count, rejected_count,
		cost_usd, duration_ms, summary, created_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		rec.ProjectID, NormalizeRepo(rec.Repo), nullInt64Ptr(rec.IssueID), nullInt64Ptr(rec.AuditID),
		nullInt64Ptr(rec.HelperRunID), rec.Phase, rec.Category, rec.CheckName, rec.Model,
		rec.JudgeModel, rec.DiffType, rec.Verdict, rec.FindingsCount, rec.ConfirmedCount, rec.FixedCount, rec.RejectedCount,
		rec.CostUSD, rec.DurationMS, kernel.TruncateBytes(rec.Summary, 1000), now)
	return err
}

// RecordCheckRuns inserts a batch of server-derived check runs (e.g.
// deterministic pre-ship gates or quality automation checks) inside one write
// transaction.
func (st *Store) RecordCheckRuns(ctx context.Context, actor *kernel.Actor, recs []CheckRunRecord) error {
	if len(recs) == 0 {
		return nil
	}
	return st.k.Write(ctx, actor, func(t *kernel.Tx) error {
		for _, rec := range recs {
			if err := st.RecordCheckRunTx(ctx, t, rec); err != nil {
				return err
			}
		}
		return nil
	})
}

// UpdateReusedCheckRunTx updates the existing quality_check_runs row for a
// reused audit_helper_runs row, preserving its original model and duration
// while folding in any re-read cost and answered counts (never double-counting).
// Returns updated=false when no prior row exists for helperRunID.
func (st *Store) UpdateReusedCheckRunTx(ctx context.Context, exec interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}, helperRunID, auditID int64, issueID *int64, answered bool, verdict string, findings, confirmed int, addedCost float64) (bool, error) {
	if helperRunID <= 0 {
		return false, nil
	}
	res, err := exec.ExecContext(ctx, `UPDATE quality_check_runs SET
		audit_id = CASE WHEN ? AND verdict NOT IN ('pass', 'fail') THEN ? ELSE audit_id END,
		issue_id = COALESCE(issue_id, ?),
		verdict = CASE WHEN ? AND verdict NOT IN ('pass', 'fail') THEN ? ELSE verdict END,
		findings_count = CASE WHEN ? AND verdict NOT IN ('pass', 'fail') THEN ? ELSE findings_count END,
		confirmed_count = CASE WHEN ? AND verdict NOT IN ('pass', 'fail') THEN ? ELSE confirmed_count END,
		cost_usd = cost_usd + ?
		WHERE helper_run_id = ?`,
		answered, auditID,
		nullInt64Ptr(issueID),
		answered, verdict,
		answered, findings,
		answered, confirmed,
		max(addedCost, 0),
		helperRunID)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// SyncAuditMarksTx updates fixed_count and rejected_count on quality_check_runs
// for auditID's LLM panel checks inside MarkAuditFindings's write transaction so
// efficacy metrics reflect real author verdicts immediately (audit H13).
func (st *Store) SyncAuditMarksTx(ctx context.Context, exec interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}, auditID int64, byCheck map[string]AuditCheckMarkCounts) error {
	if auditID <= 0 {
		return nil
	}
	// Reset LLM check counts for this audit first so re-marking a finding
	// (e.g. rejected -> fixed) never leaves stale counts behind.
	if _, err := exec.ExecContext(ctx,
		`UPDATE quality_check_runs SET fixed_count = 0, rejected_count = 0 WHERE audit_id = ? AND category = ?`,
		auditID, CategoryLLMCheck); err != nil {
		return err
	}
	for checkName, cnt := range byCheck {
		if _, err := exec.ExecContext(ctx,
			`UPDATE quality_check_runs SET fixed_count = ?, rejected_count = ?
			WHERE id = (SELECT id FROM quality_check_runs WHERE audit_id = ? AND category = ? AND check_name = ? ORDER BY created_at DESC, id DESC LIMIT 1)`,
			cnt.Fixed, cnt.Rejected, auditID, CategoryLLMCheck, checkName); err != nil {
			return err
		}
	}
	return nil
}

// SyncAuditMultiModelMarksTx updates fixed_count and rejected_count on
// multi_model council quality_check_runs rows for auditID (WP-2067).
func (st *Store) SyncAuditMultiModelMarksTx(ctx context.Context, exec interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}, auditID int64, fixed, rejected int) error {
	if auditID <= 0 {
		return nil
	}
	_, err := exec.ExecContext(ctx,
		`UPDATE quality_check_runs SET fixed_count = ?, rejected_count = ? WHERE audit_id = ? AND category = ?`,
		fixed, rejected, auditID, CategoryMultiModel)
	return err
}

// ListCheckRuns queries recent server-derived check runs using static SQL.
func (st *Store) ListCheckRuns(ctx context.Context, projectID, issueID int64, phase, checkName string, limit int) ([]CheckRunRecord, error) {
	return st.ListCheckRunsFiltered(ctx, projectID, ListCheckRunsFilter{
		IssueID:   issueID,
		Phase:     phase,
		CheckName: checkName,
		Limit:     limit,
	})
}

func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(strings.ToLower(strings.TrimSpace(s)))
}

// ListCheckRunsFiltered queries server-derived check runs using static SQL
// with optional server-side repo, category, verdict, slice, window, and search
// filters (WP-2078).
func (st *Store) ListCheckRunsFiltered(ctx context.Context, projectID int64, f ListCheckRunsFilter) ([]CheckRunRecord, error) {
	maxLimit := 200
	if f.IssueID > 0 {
		maxLimit = 500
	}
	limit := f.Limit
	if limit <= 0 || limit > maxLimit {
		limit = 50
	}
	normRepo := NormalizeRepo(f.Repo)
	phase := strings.TrimSpace(f.Phase)
	category := strings.TrimSpace(f.Category)
	checkName := strings.TrimSpace(f.CheckName)
	verdict := strings.TrimSpace(f.Verdict)

	hasModel, modelVal := 0, ""
	if f.Model != nil {
		hasModel = 1
		modelVal = *f.Model
	}
	hasJudge, judgeVal := 0, ""
	if f.JudgeModel != nil {
		hasJudge = 1
		judgeVal = *f.JudgeModel
	}
	hasDiffType, diffTypeVal := 0, ""
	if f.DiffType != nil {
		hasDiffType = 1
		diffTypeVal = *f.DiffType
	}
	hasSince, sinceMS := 0, int64(0)
	if f.Days > 0 {
		days := f.Days
		if days > 365 {
			days = 365
		}
		hasSince = 1
		sinceMS = st.k.Now().Add(-time.Duration(days) * 24 * time.Hour).UnixMilli()
	}
	qRaw := strings.TrimSpace(f.Query)
	qLike := ""
	if qRaw != "" {
		qLike = "%" + escapeLike(qRaw) + "%"
	}

	const query = `SELECT q.id, q.project_id, q.repo, q.issue_id,
		CASE WHEN i.id IS NOT NULL THEN p.key || '-' || i.number ELSE '' END,
		q.audit_id, q.helper_run_id, q.phase, q.category, q.check_name, q.model,
		q.judge_model, q.diff_type, q.verdict,
		q.findings_count, q.confirmed_count, q.fixed_count, q.rejected_count,
		q.cost_usd, q.duration_ms, q.summary, q.created_at
		FROM quality_check_runs q
		LEFT JOIN issues i ON i.id = q.issue_id
		LEFT JOIN projects p ON p.id = i.project_id
		WHERE q.project_id = ?
		  AND (? = 0 OR q.issue_id = ?)
		  AND (? = '' OR q.repo = ?)
		  AND (? = '' OR (? = 'checks' AND q.phase != 'pre_task') OR q.phase = ?)
		  AND (? = '' OR q.category = ?)
		  AND (? = '' OR q.check_name = ?)
		  AND (? = '' OR q.verdict = ?)
		  AND (? = 0 OR q.model = ?)
		  AND (? = 0 OR q.judge_model = ?)
		  AND (? = 0 OR q.diff_type = ?)
		  AND (? = 0 OR q.created_at >= ?)
		  AND (? = ''
		       OR lower(CASE WHEN i.id IS NOT NULL THEN p.key || '-' || i.number ELSE '' END) LIKE ? ESCAPE '\'
		       OR lower(q.check_name) LIKE ? ESCAPE '\'
		       OR lower(q.model) LIKE ? ESCAPE '\'
		       OR lower(q.summary) LIKE ? ESCAPE '\')
		ORDER BY q.created_at DESC, q.id DESC LIMIT ?`
	rows, err := st.k.DB.R.QueryContext(ctx, query,
		projectID,
		f.IssueID, f.IssueID,
		normRepo, normRepo,
		phase, phase, phase,
		category, category,
		checkName, checkName,
		verdict, verdict,
		hasModel, modelVal,
		hasJudge, judgeVal,
		hasDiffType, diffTypeVal,
		hasSince, sinceMS,
		qRaw, qLike, qLike, qLike, qLike,
		limit,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []CheckRunRecord{}
	for rows.Next() {
		var r CheckRunRecord
		var iid, aid, hrid sql.NullInt64
		var created int64
		if err := rows.Scan(&r.ID, &r.ProjectID, &r.Repo, &iid, &r.IssueKey,
			&aid, &hrid, &r.Phase, &r.Category, &r.CheckName, &r.Model,
			&r.JudgeModel, &r.DiffType, &r.Verdict,
			&r.FindingsCount, &r.ConfirmedCount, &r.FixedCount, &r.RejectedCount,
			&r.CostUSD, &r.DurationMS, &r.Summary, &created); err != nil {
			return nil, err
		}
		if iid.Valid {
			v := iid.Int64
			r.IssueID = &v
		}
		if aid.Valid {
			v := aid.Int64
			r.AuditID = &v
		}
		if hrid.Valid {
			v := hrid.Int64
			r.HelperRunID = &v
		}
		r.CreatedAt = time.UnixMilli(created).UTC()
		out = append(out, r)
	}
	return out, rows.Err()
}

// Efficacy computes per-check confirmation rate, author-settled precision,
// Bayesian prior weight, latency, cost, and on-read threshold alarms.
func (st *Store) Efficacy(ctx context.Context, projectID int64, repo string, days int) (*EfficacyReport, error) {
	if days <= 0 || days > 365 {
		days = 30
	}
	normRepo := NormalizeRepo(repo)
	since := st.k.Now().Add(-time.Duration(days) * 24 * time.Hour).UnixMilli()
	rep := &EfficacyReport{
		Days:    days,
		Repo:    normRepo,
		ByCheck: []CheckEfficacyStat{},
		Alarms:  []EfficacyAlarm{},
	}

	const query = `SELECT check_name, phase, category, model, judge_model, diff_type,
		count(*),
		sum(CASE WHEN verdict = 'pass' THEN 1 ELSE 0 END),
		sum(CASE WHEN verdict = 'warn' THEN 1 ELSE 0 END),
		sum(CASE WHEN verdict = 'fail' THEN 1 ELSE 0 END),
		sum(CASE WHEN verdict = 'skipped' THEN 1 ELSE 0 END),
		sum(CASE WHEN verdict = 'error' THEN 1 ELSE 0 END),
		sum(findings_count), sum(confirmed_count), sum(fixed_count), sum(rejected_count),
		avg(duration_ms), sum(cost_usd)
		FROM quality_check_runs
		WHERE project_id = ? AND created_at >= ? AND phase != ? AND (? = '' OR repo = ?)
		GROUP BY check_name, phase, category, model, judge_model, diff_type
		ORDER BY count(*) DESC, check_name ASC, model ASC, judge_model ASC, diff_type ASC`
	rows, err := st.k.DB.R.QueryContext(ctx, query, projectID, since, PhasePreTask, normRepo, normRepo)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var c CheckEfficacyStat
		if err := rows.Scan(&c.CheckName, &c.Phase, &c.Category, &c.Model, &c.JudgeModel, &c.DiffType,
			&c.Runs, &c.Passed, &c.Warned, &c.Failed, &c.Skipped, &c.Errors,
			&c.Findings, &c.Confirmed, &c.Fixed, &c.Rejected, &c.AvgMS, &c.TotalCostUSD); err != nil {
			return nil, err
		}
		if c.Findings > 0 {
			c.ConfirmationRate = round3(float64(c.Confirmed) / float64(c.Findings))
		}
		settled := c.Fixed + c.Rejected
		if settled > 0 {
			c.SettledPrecision = round3(float64(c.Fixed) / float64(settled))
			c.PriorWeight = round3(float64(1+c.Fixed) / float64(2+settled))
		} else if c.Findings > 0 {
			c.PriorWeight = round3(float64(1+c.Confirmed) / float64(2+c.Findings))
		} else {
			c.PriorWeight = 0.5
		}

		rep.TotalRuns += c.Runs
		rep.TotalCostUSD += c.TotalCostUSD
		rep.ByCheck = append(rep.ByCheck, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Evaluate alarms on rollups over the pre-split (check_name, phase, category,
	// model) grouping so splitting runs across judge_model/diff_type never silences
	// check_errors or low_precision alarms, plus slice-specific alarms for any
	// finer slice that crosses the bar when its parent rollup did not.
	type rollupKey struct {
		checkName, phase, category, model string
	}
	type rollupAgg struct {
		key      rollupKey
		runs     int
		errors   int
		fixed    int
		rejected int
		slices   []CheckEfficacyStat
	}
	var rollupOrder []rollupKey
	rollups := make(map[rollupKey]*rollupAgg)
	for _, c := range rep.ByCheck {
		k := rollupKey{c.CheckName, c.Phase, c.Category, c.Model}
		agg, ok := rollups[k]
		if !ok {
			agg = &rollupAgg{key: k}
			rollups[k] = agg
			rollupOrder = append(rollupOrder, k)
		}
		agg.runs += c.Runs
		agg.errors += c.Errors
		agg.fixed += c.Fixed
		agg.rejected += c.Rejected
		agg.slices = append(agg.slices, c)
	}
	sliceDesc := func(model, judgeModel, diffType string) string {
		d := cmp.Or(model, "default")
		if judgeModel != "" {
			d += " -> " + judgeModel
		}
		if diffType != "" {
			d += ", " + diffType
		}
		return d
	}
	for _, k := range rollupOrder {
		agg := rollups[k]
		rollupErrFired := false
		if agg.runs >= 10 && agg.errors*2 > agg.runs {
			rollupErrFired = true
			desc := cmp.Or(k.model, "default")
			if len(agg.slices) == 1 {
				desc = sliceDesc(agg.slices[0].Model, agg.slices[0].JudgeModel, agg.slices[0].DiffType)
			}
			rep.Alarms = append(rep.Alarms, EfficacyAlarm{
				Severity: "high",
				Kind:     "check_errors",
				Target:   k.checkName,
				Message:  fmt.Sprintf("Check %q (%s) errored in %d/%d runs (%.0f%%)", k.checkName, desc, agg.errors, agg.runs, float64(agg.errors)*100/float64(agg.runs)),
			})
		}
		rollupPrecFired := false
		if aggSettled := agg.fixed + agg.rejected; aggSettled >= 10 {
			prec := round3(float64(agg.fixed) / float64(aggSettled))
			if prec < 0.30 {
				rollupPrecFired = true
				desc := cmp.Or(k.model, "default")
				if len(agg.slices) == 1 {
					desc = sliceDesc(agg.slices[0].Model, agg.slices[0].JudgeModel, agg.slices[0].DiffType)
				}
				rep.Alarms = append(rep.Alarms, EfficacyAlarm{
					Severity: "medium",
					Kind:     "low_precision",
					Target:   k.checkName,
					Message:  fmt.Sprintf("Check %q (%s) has low settled precision %.0f%% (%d fixed / %d settled)", k.checkName, desc, prec*100, agg.fixed, aggSettled),
				})
			}
		}
		if len(agg.slices) <= 1 {
			continue
		}
		for _, c := range agg.slices {
			desc := sliceDesc(c.Model, c.JudgeModel, c.DiffType)
			if !rollupErrFired && c.Runs >= 10 && c.Errors*2 > c.Runs {
				rep.Alarms = append(rep.Alarms, EfficacyAlarm{
					Severity: "high",
					Kind:     "check_errors",
					Target:   c.CheckName,
					Message:  fmt.Sprintf("Check %q (%s) errored in %d/%d runs (%.0f%%)", c.CheckName, desc, c.Errors, c.Runs, float64(c.Errors)*100/float64(c.Runs)),
				})
			}
			if settled := c.Fixed + c.Rejected; !rollupPrecFired && settled >= 10 && c.SettledPrecision < 0.30 {
				rep.Alarms = append(rep.Alarms, EfficacyAlarm{
					Severity: "medium",
					Kind:     "low_precision",
					Target:   c.CheckName,
					Message:  fmt.Sprintf("Check %q (%s) has low settled precision %.0f%% (%d fixed / %d settled)", c.CheckName, desc, c.SettledPrecision*100, c.Fixed, settled),
				})
			}
		}
	}
	rep.TotalCostUSD = math.Round(rep.TotalCostUSD*10000) / 10000
	return rep, nil
}

func round3(v float64) float64 {
	return math.Round(v*1000) / 1000
}

func nullInt64Ptr(p *int64) any {
	if p == nil || *p == 0 {
		return nil
	}
	return *p
}
func effectiveCustomPhase(p string) string {
	p = strings.TrimSpace(p)
	if p == PreTaskPhasePreLaunch {
		return PreTaskPhasePreLaunch
	}
	return PreTaskPhasePostWorktree
}
