package stages

import (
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

// Store owns SQLite persistence for structured_configs, structured_decisions,
// and structured_stage_runs. Access checks belong in package core.
type Store struct {
	k *kernel.Kernel
}

// NewStore creates a structured-workflow Store backed by k.
func NewStore(k *kernel.Kernel) *Store {
	return &Store{k: k}
}

// ResolveConfig returns the effective StrategyConfig for (projectID, repo):
// repo override > project override > system defaults.
func (s *Store) ResolveConfig(ctx context.Context, projectID int64, repo string) (*ResolvedConfig, error) {
	normRepo := NormalizeRepo(repo)
	res := &ResolvedConfig{
		ProjectID:     projectID,
		Repo:          normRepo,
		Source:        SourceSystem,
		Config:        DefaultConfig(),
		RepoOverrides: []string{},
	}

	rows, err := s.k.DB.R.QueryContext(ctx, `SELECT repo, config_json, version, updated_at
		FROM structured_configs WHERE project_id = ? ORDER BY repo ASC`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var (
		hasProject bool
		projCfg    StrategyConfig
		projVer    int
		projAt     time.Time

		hasRepo bool
		repoCfg StrategyConfig
		repoVer int
		repoAt  time.Time
	)

	for rows.Next() {
		var rSlug, raw string
		var ver int
		var atMS int64
		if err := rows.Scan(&rSlug, &raw, &ver, &atMS); err != nil {
			return nil, err
		}
		var parsed StrategyConfig
		if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
			return nil, fmt.Errorf("parse structured config for repo %q: %w", rSlug, err)
		}
		if rSlug == "" {
			hasProject = true
			projCfg = parsed
			projVer = ver
			projAt = time.UnixMilli(atMS).UTC()
		} else {
			res.RepoOverrides = append(res.RepoOverrides, rSlug)
			if normRepo != "" && rSlug == normRepo {
				hasRepo = true
				repoCfg = parsed
				repoVer = ver
				repoAt = time.UnixMilli(atMS).UTC()
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	if hasRepo {
		res.Source = SourceRepo
		res.Config = repoCfg
		res.Version = repoVer
		res.UpdatedAt = &repoAt
	} else if hasProject {
		res.Source = SourceProject
		res.Config = projCfg
		res.Version = projVer
		res.UpdatedAt = &projAt
	}
	return res, nil
}

// SaveConfig validates and persists a project or per-repo StrategyConfig with
// optimistic concurrency (expected_version) and emits EvConfigUpdated.
func (s *Store) SaveConfig(ctx context.Context, actor *kernel.Actor, projectID int64, repo string, in SaveConfigInput) (*ResolvedConfig, error) {
	normRepo := NormalizeRepo(repo)
	validated, err := ValidateConfig(in.Config)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(validated)
	if err != nil {
		return nil, err
	}
	now := s.k.NowMS()
	var updatedBy any
	if actor != nil && actor.User != nil && actor.User.ID > 0 {
		updatedBy = actor.User.ID
	}

	err = s.k.Write(ctx, actor, func(t *kernel.Tx) error {
		var curVer int
		err := t.QueryRowContext(ctx, `SELECT version FROM structured_configs WHERE project_id = ? AND repo = ?`, projectID, normRepo).Scan(&curVer)
		exists := err == nil
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if in.ExpectedVersion != nil && *in.ExpectedVersion != curVer {
			return fmt.Errorf("structured config version mismatch (have %d, expected %d): %w", curVer, *in.ExpectedVersion, kernel.ErrConflict)
		}
		nextVer := curVer + 1
		if exists {
			if _, err := t.ExecContext(ctx, `UPDATE structured_configs SET config_json = ?, version = ?, updated_by = ?, updated_at = ? WHERE project_id = ? AND repo = ?`,
				string(raw), nextVer, updatedBy, now, projectID, normRepo); err != nil {
				return err
			}
		} else {
			if _, err := t.ExecContext(ctx, `INSERT INTO structured_configs(project_id, repo, config_json, version, updated_by, created_at, updated_at) VALUES (?,?,?,?,?,?,?)`,
				projectID, normRepo, string(raw), nextVer, updatedBy, now, now); err != nil {
				return err
			}
		}
		t.Emit(&kernel.Event{
			Kind:      EvConfigUpdated,
			ProjectID: projectID,
			Field:     "strategy_config",
			New:       validated.Mode,
			Data:      map[string]any{"repo": normRepo, "version": nextVer},
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.ResolveConfig(ctx, projectID, normRepo)
}

// ResetConfig deletes a project or per-repo override so it inherits defaults.
func (s *Store) ResetConfig(ctx context.Context, actor *kernel.Actor, projectID int64, repo string, expectedVersion *int) (*ResolvedConfig, error) {
	normRepo := NormalizeRepo(repo)
	err := s.k.Write(ctx, actor, func(t *kernel.Tx) error {
		var curVer int
		err := t.QueryRowContext(ctx, `SELECT version FROM structured_configs WHERE project_id = ? AND repo = ?`, projectID, normRepo).Scan(&curVer)
		if errors.Is(err, sql.ErrNoRows) {
			if expectedVersion != nil && *expectedVersion != 0 {
				return fmt.Errorf("structured config version mismatch (have 0, expected %d): %w", *expectedVersion, kernel.ErrConflict)
			}
			return nil
		}
		if err != nil {
			return err
		}
		if expectedVersion != nil && *expectedVersion != curVer {
			return fmt.Errorf("structured config version mismatch (have %d, expected %d): %w", curVer, *expectedVersion, kernel.ErrConflict)
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM structured_configs WHERE project_id = ? AND repo = ?`, projectID, normRepo); err != nil {
			return err
		}
		t.Emit(&kernel.Event{
			Kind:      EvConfigUpdated,
			ProjectID: projectID,
			Field:     "strategy_config_reset",
			Data:      map[string]any{"repo": normRepo},
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.ResolveConfig(ctx, projectID, normRepo)
}

// RecordDecision inserts a strategy decision row and returns its ID.
func (s *Store) RecordDecision(ctx context.Context, actor *kernel.Actor, dec StrategyDecision) (int64, error) {
	sigJSON, err := json.Marshal(dec.Signals)
	if err != nil {
		return 0, err
	}
	reasons := dec.Reasons
	if reasons == nil {
		reasons = []string{}
	}
	reasonJSON, err := json.Marshal(reasons)
	if err != nil {
		return 0, err
	}
	now := s.k.NowMS()
	var id int64
	err = s.k.Write(ctx, actor, func(t *kernel.Tx) error {
		return t.QueryRowContext(ctx, `INSERT INTO structured_decisions
			(project_id, issue_id, repo, strategy, risk_score, signals_json, reasons_json, override_by, outcome, review_rounds, findings_total, decided_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?) RETURNING id`,
			dec.ProjectID, dec.IssueID, NormalizeRepo(dec.Repo), dec.Strategy, dec.RiskScore,
			string(sigJSON), string(reasonJSON), dec.OverrideBy, dec.Outcome, dec.ReviewRounds, dec.FindingsTotal, now).Scan(&id)
	})
	return id, err
}

func updateDecisionOutcomeTx(ctx context.Context, t *kernel.Tx, targetID int64, outcome string, addRounds, addFindings int, now int64) error {
	if targetID <= 0 {
		return nil
	}
	if outcome != "" {
		_, err := t.ExecContext(ctx, `UPDATE structured_decisions
			SET outcome = CASE WHEN outcome = '' THEN ? ELSE outcome END,
				review_rounds = review_rounds + ?,
				findings_total = findings_total + ?,
				completed_at = coalesce(completed_at, ?)
			WHERE id = ?`, outcome, addRounds, addFindings, now, targetID)
		return err
	}
	_, err := t.ExecContext(ctx, `UPDATE structured_decisions
		SET review_rounds = review_rounds + ?,
			findings_total = findings_total + ?
		WHERE id = ?`, addRounds, addFindings, targetID)
	return err
}

// RecordOutcome updates the latest uncompleted strategy decision for an issue
// (or a specific decisionID when non-zero) with its outcome and review metrics (H9).
func (s *Store) RecordOutcome(ctx context.Context, actor *kernel.Actor, issueID int64, decisionID int64, outcome string, addRounds, addFindings int) error {
	now := s.k.NowMS()
	return s.k.Write(ctx, actor, func(t *kernel.Tx) error {
		targetID := decisionID
		if targetID == 0 {
			err := t.QueryRowContext(ctx, `SELECT id FROM structured_decisions
				WHERE issue_id = ? AND outcome = '' ORDER BY decided_at DESC, id DESC LIMIT 1`, issueID).Scan(&targetID)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
		}
		return updateDecisionOutcomeTx(ctx, t, targetID, outcome, addRounds, addFindings, now)
	})
}

// RecordReleasedOneshotOutcome marks an undecided one-shot decision as released
// without clobbering an active structured workflow's decision (2465.24).
func (s *Store) RecordReleasedOneshotOutcome(ctx context.Context, actor *kernel.Actor, issueID int64) error {
	now := s.k.NowMS()
	return s.k.Write(ctx, actor, func(t *kernel.Tx) error {
		var targetID int64
		err := t.QueryRowContext(ctx, `SELECT id FROM structured_decisions
			WHERE issue_id = ? AND strategy = ? AND outcome = '' ORDER BY decided_at DESC, id DESC LIMIT 1`,
			issueID, StrategyOneshot).Scan(&targetID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return updateDecisionOutcomeTx(ctx, t, targetID, OutcomeReleased, 0, 0, now)
	})
}

// LatestDecision returns the most recent StrategyDecision for an issue, or nil.
func (s *Store) LatestDecision(ctx context.Context, issueID int64) (*StrategyDecision, error) {
	row := s.k.DB.R.QueryRowContext(ctx, `SELECT d.id, d.project_id, d.issue_id, p.key || '-' || i.number,
		d.repo, d.strategy, d.risk_score, d.signals_json, d.reasons_json, d.override_by,
		d.outcome, d.review_rounds, d.findings_total, d.decided_at, d.completed_at
		FROM structured_decisions d
		JOIN issues i ON i.id = d.issue_id
		JOIN projects p ON p.id = d.project_id
		WHERE d.issue_id = ? ORDER BY d.decided_at DESC, d.id DESC LIMIT 1`, issueID)
	d, err := scanDecision(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return d, err
}

// OutcomeStats aggregates measured outcomes by strategy over the last `days` days.
func (s *Store) OutcomeStats(ctx context.Context, projectID int64, repo string, days int) (*OutcomeReport, error) {
	if days <= 0 {
		days = 30
	}
	if days > 365 {
		days = 365
	}
	normRepo := NormalizeRepo(repo)
	cutoff := s.k.Now().AddDate(0, 0, -days).UnixMilli()

	var (
		rows *sql.Rows
		err  error
	)
	if normRepo != "" {
		rows, err = s.k.DB.R.QueryContext(ctx, `SELECT strategy,
			count(*),
			sum(CASE WHEN outcome = 'shipped' THEN 1 ELSE 0 END),
			sum(CASE WHEN outcome = 'failed' THEN 1 ELSE 0 END),
			sum(CASE WHEN outcome = 'aborted' THEN 1 ELSE 0 END),
			sum(CASE WHEN outcome = 'released' THEN 1 ELSE 0 END),
			sum(CASE WHEN outcome = '' THEN 1 ELSE 0 END),
			coalesce(avg(risk_score), 0),
			coalesce(avg(review_rounds), 0),
			coalesce(sum(findings_total), 0)
			FROM structured_decisions
			WHERE project_id = ? AND repo = ? AND decided_at >= ?
			GROUP BY strategy ORDER BY strategy ASC`, projectID, normRepo, cutoff)
	} else {
		rows, err = s.k.DB.R.QueryContext(ctx, `SELECT strategy,
			count(*),
			sum(CASE WHEN outcome = 'shipped' THEN 1 ELSE 0 END),
			sum(CASE WHEN outcome = 'failed' THEN 1 ELSE 0 END),
			sum(CASE WHEN outcome = 'aborted' THEN 1 ELSE 0 END),
			sum(CASE WHEN outcome = 'released' THEN 1 ELSE 0 END),
			sum(CASE WHEN outcome = '' THEN 1 ELSE 0 END),
			coalesce(avg(risk_score), 0),
			coalesce(avg(review_rounds), 0),
			coalesce(sum(findings_total), 0)
			FROM structured_decisions
			WHERE project_id = ? AND decided_at >= ?
			GROUP BY strategy ORDER BY strategy ASC`, projectID, cutoff)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	rep := &OutcomeReport{
		Days:    days,
		Repo:    normRepo,
		Buckets: []StrategyBucket{},
	}
	for rows.Next() {
		var b StrategyBucket
		if err := rows.Scan(&b.Strategy, &b.Total, &b.Shipped, &b.Failed, &b.Aborted, &b.Released, &b.InFlight,
			&b.AvgRiskScore, &b.AvgReviewRounds, &b.TotalFindings); err != nil {
			return nil, err
		}
		settled := b.Total - b.InFlight
		if settled > 0 {
			b.ShipRate = math.Round(float64(b.Shipped)/float64(settled)*1000) / 1000
		}
		b.AvgRiskScore = math.Round(b.AvgRiskScore*100) / 100
		b.AvgReviewRounds = math.Round(b.AvgReviewRounds*100) / 100
		rep.Total += b.Total
		rep.Buckets = append(rep.Buckets, b)
	}
	return rep, rows.Err()
}

// InitStages atomically creates the enabled stage rows for an issue inside a
// single write transaction. Concurrent calls return the existing active stage
// runs without duplicating rows (H8). Refuses when all stages are disabled (H8).
// startIndex lets workflow-backed runs begin at the issue's current step (2465.10).
func (s *Store) InitStages(ctx context.Context, actor *kernel.Actor, projectID, issueID int64, decisionID *int64, repo string, specs []StageSpec, branch, worktree string, sessionID *int64, startIndex ...int) ([]StageRun, bool, error) {
	enabled := EnabledStages(specs)
	if len(enabled) == 0 {
		return nil, false, kernel.Invalid("cannot start structured workflow: all stages are disabled")
	}
	startIdx := 0
	if len(startIndex) > 0 && startIndex[0] > 0 && startIndex[0] < len(enabled) {
		startIdx = startIndex[0]
	}
	normRepo := NormalizeRepo(repo)
	now := s.k.NowMS()
	created := false

	err := s.k.Write(ctx, actor, func(t *kernel.Tx) error {
		var activeCount int
		if err := t.QueryRowContext(ctx, `SELECT count(*) FROM structured_stage_runs
			WHERE issue_id = ? AND state IN (?, ?, ?, ?)`, issueID, StatePending, StateWorking, StateReviewing, StateRevising).Scan(&activeCount); err != nil {
			return err
		}
		if activeCount > 0 {
			return nil
		}
		for i, st := range enabled {
			state := StatePending
			var startedAt, finishedAt any
			switch {
			case i < startIdx:
				state = StateDone
				startedAt = now
				finishedAt = now
			case i == startIdx:
				state = StateWorking
				startedAt = now
			}
			maxR := st.MaxReviewRounds
			if st.ReviewEnabled && maxR <= 0 {
				maxR = DefaultMaxReviewRounds
			}
			var rowSess *int64
			if i <= startIdx {
				rowSess = sessionID
			}
			if _, err := t.ExecContext(ctx, `INSERT INTO structured_stage_runs
				(project_id, issue_id, decision_id, repo, stage_index, stage_id, stage_name, state,
				 fresh_session, blind, allow_red_tests, non_diff_review, from_workflow, stage_agent, review_enabled,
				 first_review_model, followup_review_model, done_condition, instructions,
				 review_round, max_rounds, session_id, branch, worktree, reflexion_json, started_at, finished_at, updated_at)
				VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
				projectID, issueID, decisionID, normRepo, i, st.ID, st.Name, state,
				boolInt(st.FreshSession), boolInt(st.Blind), boolInt(st.AllowRedTests), boolInt(st.NonDiffReview), boolInt(st.FromWorkflow), st.StageAgent, boolInt(st.ReviewEnabled),
				st.FirstReviewModel, st.FollowupReviewModel, st.DoneCondition, st.Instructions,
				0, maxR, rowSess, strings.TrimSpace(branch), strings.TrimSpace(worktree), "[]", startedAt, finishedAt, now); err != nil {
				return err
			}
		}
		created = true
		t.Emit(&kernel.Event{
			Kind:      EvStageUpdated,
			ProjectID: projectID,
			IssueID:   issueID,
			Field:     "started",
			New:       enabled[startIdx].ID,
			Data:      map[string]any{"stage_count": len(enabled), "repo": normRepo},
		})
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	runs, err := s.ListStages(ctx, issueID)
	return runs, created, err
}

type stageQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// ListStages returns the latest structured workflow batch of stage runs for an issue.
func (s *Store) ListStages(ctx context.Context, issueID int64) ([]StageRun, error) {
	return s.listStages(ctx, s.k.DB.R, issueID)
}

// ListStagesTx returns the latest structured workflow batch of stage runs
// inside an existing write transaction (or s.k.DB.R when t is nil).
func (s *Store) ListStagesTx(ctx context.Context, t *kernel.Tx, issueID int64) ([]StageRun, error) {
	if t == nil {
		return s.listStages(ctx, s.k.DB.R, issueID)
	}
	return s.listStages(ctx, t, issueID)
}

func (s *Store) listStages(ctx context.Context, q stageQueryer, issueID int64) ([]StageRun, error) {
	var latestID int64
	var decID sql.NullInt64
	err := q.QueryRowContext(ctx, `SELECT id, decision_id FROM structured_stage_runs
		WHERE issue_id = ? ORDER BY id DESC LIMIT 1`, issueID).Scan(&latestID, &decID)
	if errors.Is(err, sql.ErrNoRows) {
		return []StageRun{}, nil
	}
	if err != nil {
		return nil, err
	}
	var rows *sql.Rows
	if decID.Valid {
		rows, err = q.QueryContext(ctx, `SELECT `+stageCols+` FROM structured_stage_runs
			WHERE issue_id = ? AND decision_id = ? ORDER BY stage_index ASC, id ASC`, issueID, decID.Int64)
	} else {
		rows, err = q.QueryContext(ctx, `SELECT `+stageCols+` FROM structured_stage_runs
			WHERE issue_id = ? AND decision_id IS NULL ORDER BY stage_index ASC, id ASC`, issueID)
	}
	if err != nil {
		return nil, err
	}
	return scanStages(rows)
}

// HeldStage returns the stage run in the issue's latest batch that can be held
// by a session: the active (working, reviewing, or revising) stage if one
// exists, otherwise the failed stage, or nil if none (WP-2679).
func (s *Store) HeldStage(ctx context.Context, issueID int64) (*StageRun, error) {
	return s.HeldStageTx(ctx, nil, issueID)
}

// HeldStageTx is HeldStage inside an existing write transaction (or s.k.DB.R
// when t is nil) (WP-2679).
func (s *Store) HeldStageTx(ctx context.Context, t *kernel.Tx, issueID int64) (*StageRun, error) {
	runs, err := s.ListStagesTx(ctx, t, issueID)
	if err != nil || len(runs) == 0 {
		return nil, err
	}
	var failed *StageRun
	for i := range runs {
		if IsActiveState(runs[i].State) {
			st := runs[i]
			return &st, nil
		}
		if runs[i].State == StateFailed && failed == nil {
			st := runs[i]
			failed = &st
		}
	}
	return failed, nil
}

// LastAuthorSession returns the most recent non-zero author_session recorded in
// ref, or 0 if none is present.
func LastAuthorSession(ref []ReflexionEntry) int64 {
	for i := len(ref) - 1; i >= 0; i-- {
		if ref[i].AuthorSession > 0 {
			return ref[i].AuthorSession
		}
	}
	return 0
}

func appendAuthorSession(ref []ReflexionEntry, authorSess int64, round int, now int64) []ReflexionEntry {
	if authorSess <= 0 || LastAuthorSession(ref) == authorSess {
		return ref
	}
	if len(ref) > 0 && ref[len(ref)-1].AuthorSession == 0 {
		ref[len(ref)-1].AuthorSession = authorSess
		return ref
	}
	return append(ref, ReflexionEntry{
		Round:         round,
		Kind:          ReflexionKindSessionOwner,
		AuthorSession: authorSess,
		At:            now,
	})
}

func resolveAuthorSession(stID int64, curSessID sql.NullInt64, curRefJSON string, fallback *int64) (int64, error) {
	if curSessID.Valid && curSessID.Int64 > 0 {
		return curSessID.Int64, nil
	}
	if curRefJSON != "" && curRefJSON != "[]" {
		var dbRef []ReflexionEntry
		if err := json.Unmarshal([]byte(curRefJSON), &dbRef); err != nil {
			return 0, fmt.Errorf("unmarshal reflexion_json for stage %d: %w", stID, err)
		}
		if author := LastAuthorSession(dbRef); author > 0 {
			return author, nil
		}
	}
	if fallback != nil && *fallback > 0 {
		return *fallback, nil
	}
	return 0, nil
}

func resolveReviewingSession(curState string, curSessID sql.NullInt64, desired *int64) *int64 {
	if curState != StateReviewing || desired == nil {
		return desired
	}
	if !curSessID.Valid {
		return nil
	}
	v := curSessID.Int64
	return &v
}

// FailStage marks a stage run as failed (optimistically guarding its current
// state so concurrent aborts cannot be overwritten), skips remaining pending
// stages in the same batch, and records OutcomeFailed on the decision (C5, 2465.17).
func (s *Store) FailStage(ctx context.Context, actor *kernel.Actor, st StageRun, reason string, addRounds, addFindings int, expectedStates ...string) (bool, error) {
	now := s.k.NowMS()
	updated := false
	err := s.k.Write(ctx, actor, func(t *kernel.Tx) error {
		var curState, curRefJSON string
		var curSessID sql.NullInt64
		if err := t.QueryRowContext(ctx, `SELECT state, session_id, reflexion_json FROM structured_stage_runs WHERE id = ?`, st.ID).Scan(&curState, &curSessID, &curRefJSON); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		if len(expectedStates) > 0 {
			matched := false
			for _, es := range expectedStates {
				if curState == es {
					matched = true
					break
				}
			}
			if !matched {
				return nil
			}
		}
		ref := make([]ReflexionEntry, len(st.Reflexion))
		copy(ref, st.Reflexion)
		authorSess, err := resolveAuthorSession(st.ID, curSessID, curRefJSON, st.SessionID)
		if err != nil {
			return err
		}
		ref = appendAuthorSession(ref, authorSess, st.ReviewRound, now)
		// Never rebind or overwrite session_id from a caller's possibly stale
		// StageRun on failure: clear session_id when the caller explicitly passed
		// nil (lapsed session), otherwise preserve the row's current DB session_id
		// so a concurrent unbind (NULL) or rebind is never reverted (WP-2679).
		var effectiveSess *int64
		if st.SessionID != nil && curSessID.Valid && curSessID.Int64 > 0 {
			v := curSessID.Int64
			effectiveSess = &v
		}
		refJSON, err := json.Marshal(ref)
		if err != nil {
			return err
		}
		res, err := t.ExecContext(ctx, `UPDATE structured_stage_runs SET
			state = ?, session_id = ?, last_summary = ?, reflexion_json = ?, finished_at = coalesce(finished_at, ?), updated_at = ?
			WHERE id = ?`, StateFailed, effectiveSess, strings.TrimSpace(reason), string(refJSON), now, now, st.ID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		updated = true
		if st.DecisionID != nil {
			if _, err := t.ExecContext(ctx, `UPDATE structured_stage_runs SET
				state = ?, finished_at = coalesce(finished_at, ?), updated_at = ?
				WHERE issue_id = ? AND decision_id = ? AND state = ? AND stage_index > ?`,
				StateSkipped, now, now, st.IssueID, *st.DecisionID, StatePending, st.StageIndex); err != nil {
				return err
			}
		} else {
			if _, err := t.ExecContext(ctx, `UPDATE structured_stage_runs SET
				state = ?, finished_at = coalesce(finished_at, ?), updated_at = ?
				WHERE issue_id = ? AND decision_id IS NULL AND state = ? AND stage_index > ?`,
				StateSkipped, now, now, st.IssueID, StatePending, st.StageIndex); err != nil {
				return err
			}
		}
		if st.DecisionID != nil && *st.DecisionID > 0 {
			if err := updateDecisionOutcomeTx(ctx, t, *st.DecisionID, OutcomeFailed, addRounds, addFindings, now); err != nil {
				return err
			}
		}
		t.Emit(&kernel.Event{
			Kind:      EvStageUpdated,
			ProjectID: st.ProjectID,
			IssueID:   st.IssueID,
			Field:     "failed",
			New:       StateFailed,
			Data:      map[string]any{"stage_id": st.StageID, "stage_run_id": st.ID, "review_round": st.ReviewRound, "reason": reason},
		})
		return nil
	})
	return updated, err
}

// FallbackStage atomically marks st as fallback (guarded by expectedStates),
// skips intermediate pending stages (or all remaining pending stages when
// nextShipStage is nil), activates nextShipStage as working when provided,
// keeps structured_decisions.outcome empty so shipping later records
// OutcomeShipped, and emits EvStageUpdated (WP-2353).
func (s *Store) FallbackStage(ctx context.Context, actor *kernel.Actor, st StageRun, nextShipStage *StageRun, reason string, addRounds, addFindings int, expectedStates ...string) (bool, error) {
	ref := st.Reflexion
	if ref == nil {
		ref = []ReflexionEntry{}
	}
	refJSON, err := json.Marshal(ref)
	if err != nil {
		return false, err
	}
	var nextRefJSON []byte
	if nextShipStage != nil {
		nextRef := nextShipStage.Reflexion
		if nextRef == nil {
			nextRef = []ReflexionEntry{}
		}
		nextRefJSON, err = json.Marshal(nextRef)
		if err != nil {
			return false, err
		}
	}
	now := s.k.NowMS()
	trimmedReason := strings.TrimSpace(reason)
	updated := false
	err = s.k.Write(ctx, actor, func(t *kernel.Tx) error {
		var prevState string
		var curSessID sql.NullInt64
		if err := t.QueryRowContext(ctx, `SELECT state, session_id FROM structured_stage_runs WHERE id = ?`, st.ID).Scan(&prevState, &curSessID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		if len(expectedStates) > 0 {
			matched := false
			for _, es := range expectedStates {
				if prevState == es {
					matched = true
					break
				}
			}
			if !matched {
				return nil
			}
		}
		res, err := t.ExecContext(ctx, `UPDATE structured_stage_runs SET
			state = ?, last_summary = ?, reflexion_json = ?, finished_at = coalesce(finished_at, ?), updated_at = ?
			WHERE id = ?`, StateFallback, trimmedReason, string(refJSON), now, now, st.ID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		if nextShipStage != nil {
			var nextCur string
			if err := t.QueryRowContext(ctx, `SELECT state FROM structured_stage_runs WHERE id = ?`, nextShipStage.ID).Scan(&nextCur); err != nil {
				return err
			}
			if nextCur != StatePending && (prevState != StateFailed || nextCur != StateSkipped) {
				return kernel.Invalid("next stage %q changed state concurrently", nextShipStage.StageName)
			}
			if st.DecisionID != nil {
				if _, err := t.ExecContext(ctx, `UPDATE structured_stage_runs SET
					state = ?, finished_at = coalesce(finished_at, ?), updated_at = ?
					WHERE issue_id = ? AND decision_id = ? AND state = ? AND stage_index > ? AND stage_index < ?`,
					StateSkipped, now, now, st.IssueID, *st.DecisionID, StatePending, st.StageIndex, nextShipStage.StageIndex); err != nil {
					return err
				}
			} else {
				if _, err := t.ExecContext(ctx, `UPDATE structured_stage_runs SET
					state = ?, finished_at = coalesce(finished_at, ?), updated_at = ?
					WHERE issue_id = ? AND decision_id IS NULL AND state = ? AND stage_index > ? AND stage_index < ?`,
					StateSkipped, now, now, st.IssueID, StatePending, st.StageIndex, nextShipStage.StageIndex); err != nil {
					return err
				}
			}
			startedMS := any(now)
			if nextShipStage.StartedAt != nil {
				startedMS = nextShipStage.StartedAt.UnixMilli()
			}
			shipSess := resolveReviewingSession(prevState, curSessID, nextShipStage.SessionID)
			nres, err := t.ExecContext(ctx, `UPDATE structured_stage_runs SET
				state = ?, repo = ?, branch = ?, worktree = ?, artifact_ref = ?,
				reflexion_json = ?, session_id = ?, started_at = ?, finished_at = NULL, updated_at = ?
				WHERE id = ? AND state = ?`,
				StateWorking, NormalizeRepo(nextShipStage.Repo), strings.TrimSpace(nextShipStage.Branch), strings.TrimSpace(nextShipStage.Worktree),
				strings.TrimSpace(nextShipStage.ArtifactRef), string(nextRefJSON), shipSess, startedMS, now, nextShipStage.ID, nextCur)
			if err != nil {
				return err
			}
			if n, _ := nres.RowsAffected(); n == 0 {
				return kernel.Invalid("next stage %q changed state concurrently", nextShipStage.StageName)
			}
			t.Emit(&kernel.Event{
				Kind:      EvStageUpdated,
				ProjectID: nextShipStage.ProjectID,
				IssueID:   nextShipStage.IssueID,
				Field:     "working",
				New:       StateWorking,
				Data:      map[string]any{"stage_id": nextShipStage.StageID, "stage_run_id": nextShipStage.ID},
			})
		} else {
			if st.DecisionID != nil {
				if _, err := t.ExecContext(ctx, `UPDATE structured_stage_runs SET
					state = ?, finished_at = coalesce(finished_at, ?), updated_at = ?
					WHERE issue_id = ? AND decision_id = ? AND state = ? AND stage_index > ?`,
					StateSkipped, now, now, st.IssueID, *st.DecisionID, StatePending, st.StageIndex); err != nil {
					return err
				}
			} else {
				if _, err := t.ExecContext(ctx, `UPDATE structured_stage_runs SET
					state = ?, finished_at = coalesce(finished_at, ?), updated_at = ?
					WHERE issue_id = ? AND decision_id IS NULL AND state = ? AND stage_index > ?`,
					StateSkipped, now, now, st.IssueID, StatePending, st.StageIndex); err != nil {
					return err
				}
			}
		}
		if st.DecisionID != nil && *st.DecisionID > 0 {
			if prevState == StateFailed {
				if _, err := t.ExecContext(ctx, `UPDATE structured_decisions SET outcome = '', completed_at = NULL WHERE id = ? AND outcome = ?`,
					*st.DecisionID, OutcomeFailed); err != nil {
					return err
				}
			}
			if err := updateDecisionOutcomeTx(ctx, t, *st.DecisionID, "", addRounds, addFindings, now); err != nil {
				return err
			}
		}
		t.Emit(&kernel.Event{
			Kind:      EvStageUpdated,
			ProjectID: st.ProjectID,
			IssueID:   st.IssueID,
			Field:     "fallback",
			New:       StateFallback,
			Data:      map[string]any{"stage_id": st.StageID, "stage_run_id": st.ID, "review_round": st.ReviewRound, "reason": trimmedReason},
		})
		updated = true
		return nil
	})
	return updated, err
}

// CountAutoRecoveredBatches counts distinct structured workflow batches on
// issueID that were autonomously archived on stale failed-stage reclaim (WP-2353).
func (s *Store) CountAutoRecoveredBatches(ctx context.Context, issueID int64) (int, error) {
	return s.countAutoRecoveredBatches(ctx, s.k.DB.R, issueID)
}

// CountAutoRecoveredBatchesTx is CountAutoRecoveredBatches inside an existing
// write transaction (or s.k.DB.R when t is nil).
func (s *Store) CountAutoRecoveredBatchesTx(ctx context.Context, t *kernel.Tx, issueID int64) (int, error) {
	if t == nil {
		return s.countAutoRecoveredBatches(ctx, s.k.DB.R, issueID)
	}
	return s.countAutoRecoveredBatches(ctx, t, issueID)
}

func (s *Store) countAutoRecoveredBatches(ctx context.Context, q stageQueryer, issueID int64) (int, error) {
	var count int
	err := q.QueryRowContext(ctx, `SELECT count(DISTINCT coalesce(decision_id, -id))
		FROM structured_stage_runs
		WHERE issue_id = ? AND state = ? AND last_summary LIKE ?`,
		issueID, StateAborted, AutoRecoveredStageReasonPrefix+"%").Scan(&count)
	return count, err
}

func timePtrMS(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UnixMilli()
}

// AdvanceStage atomically marks doneStage as done (guarded by expectedDoneState)
// and, if nextStage is non-nil, transitions nextStage from pending to working
// inside a single transaction so a partial failure can never leave pending
// stages stranded or open the ship gate (2525.13).
func (s *Store) AdvanceStage(ctx context.Context, actor *kernel.Actor, doneStage StageRun, nextStage *StageRun, expectedDoneState string) (bool, error) {
	now := s.k.NowMS()
	doneRefSlice := doneStage.Reflexion
	if doneRefSlice == nil {
		doneRefSlice = []ReflexionEntry{}
	}
	doneRef, err := json.Marshal(doneRefSlice)
	if err != nil {
		return false, err
	}
	var nextRef []byte
	if nextStage != nil {
		nextRefSlice := nextStage.Reflexion
		if nextRefSlice == nil {
			nextRefSlice = []ReflexionEntry{}
		}
		nextRef, err = json.Marshal(nextRefSlice)
		if err != nil {
			return false, err
		}
	}
	advanced := false
	err = s.k.Write(ctx, actor, func(t *kernel.Tx) error {
		var curState string
		var curSessID sql.NullInt64
		if err := t.QueryRowContext(ctx, `SELECT state, session_id FROM structured_stage_runs WHERE id = ?`, doneStage.ID).Scan(&curState, &curSessID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		if expectedDoneState != "" && curState != expectedDoneState {
			return nil
		}
		doneSess := resolveReviewingSession(curState, curSessID, doneStage.SessionID)
		res, err := t.ExecContext(ctx, `UPDATE structured_stage_runs SET
			state = ?, review_enabled = ?, first_review_model = ?, followup_review_model = ?, max_rounds = ?,
			review_round = ?, audit_id = ?, repo = ?, branch = ?, worktree = ?, artifact_ref = ?,
			last_summary = ?, reflexion_json = ?, session_id = ?, finished_at = ?, updated_at = ?
			WHERE id = ?`,
			StateDone, boolInt(doneStage.ReviewEnabled), doneStage.FirstReviewModel, doneStage.FollowupReviewModel, doneStage.MaxRounds,
			doneStage.ReviewRound, doneStage.AuditID, NormalizeRepo(doneStage.Repo), doneStage.Branch, doneStage.Worktree,
			doneStage.ArtifactRef, doneStage.LastSummary, string(doneRef), doneSess, timePtrMS(doneStage.FinishedAt), now, doneStage.ID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		if nextStage != nil {
			var nextCur string
			if err := t.QueryRowContext(ctx, `SELECT state FROM structured_stage_runs WHERE id = ?`, nextStage.ID).Scan(&nextCur); err != nil {
				return err
			}
			if nextCur != StatePending {
				return kernel.Invalid("next stage %q changed state concurrently", nextStage.StageName)
			}
			nextSess := nextStage.SessionID
			if curState == StateReviewing && nextSess != nil {
				if doneSess == nil {
					nextSess = nil
				} else {
					nextSess = doneSess
				}
			}
			if _, err := t.ExecContext(ctx, `UPDATE structured_stage_runs SET
				state = ?, repo = ?, branch = ?, worktree = ?, artifact_ref = ?,
				reflexion_json = ?, session_id = ?, started_at = ?, updated_at = ?
				WHERE id = ? AND state = ?`,
				StateWorking, NormalizeRepo(nextStage.Repo), nextStage.Branch, nextStage.Worktree,
				nextStage.ArtifactRef, string(nextRef), nextSess, timePtrMS(nextStage.StartedAt), now, nextStage.ID, StatePending); err != nil {
				return err
			}
			t.Emit(&kernel.Event{
				Kind:      EvStageUpdated,
				ProjectID: nextStage.ProjectID,
				IssueID:   nextStage.IssueID,
				Field:     "working",
				New:       StateWorking,
				Data:      map[string]any{"stage_id": nextStage.StageID, "stage_run_id": nextStage.ID},
			})
		}
		t.Emit(&kernel.Event{
			Kind:      EvStageUpdated,
			ProjectID: doneStage.ProjectID,
			IssueID:   doneStage.IssueID,
			Field:     "done",
			New:       StateDone,
			Data:      map[string]any{"stage_id": doneStage.StageID, "stage_run_id": doneStage.ID},
		})
		advanced = true
		return nil
	})
	return advanced, err
}

// UnbindSession clears session_id on active or failed structured stages for an
// issue when the session releases or ends the task (2525.1, WP-2679).
func (s *Store) UnbindSession(ctx context.Context, actor *kernel.Actor, issueID, sessionID int64) error {
	if issueID == 0 || sessionID == 0 {
		return nil
	}
	return s.k.Write(ctx, actor, func(t *kernel.Tx) error {
		return s.UnbindSessionTx(ctx, t, issueID, sessionID)
	})
}

// UnbindSessionTx clears session_id on active or failed structured stages
// inside an existing write transaction. Pass issueID=0 to unbind every stage
// held by sessionID (e.g. on SessionEnd), or sessionID=0 to unbind every stage
// on issueID (e.g. when stranding a task without a recorded session).
// For StateReviewing rows, the unbound session_id is preserved as a private
// ReflexionKindSessionOwner entry before clearing so anti-self-reset still
// identifies the submitting session if the in-flight audit later fails (WP-2679).
func (s *Store) UnbindSessionTx(ctx context.Context, t *kernel.Tx, issueID, sessionID int64) error {
	if issueID == 0 && sessionID == 0 {
		return nil
	}
	now := s.k.NowMS()
	if err := s.preserveStageAuthorTx(ctx, t, issueID, sessionID, now); err != nil {
		return err
	}
	switch {
	case issueID > 0 && sessionID > 0:
		_, err := t.ExecContext(ctx, `UPDATE structured_stage_runs SET session_id = NULL, updated_at = ?
			WHERE issue_id = ? AND session_id = ? AND state IN (?, ?, ?, ?)`,
			now, issueID, sessionID, StateWorking, StateReviewing, StateRevising, StateFailed)
		return err
	case sessionID > 0:
		_, err := t.ExecContext(ctx, `UPDATE structured_stage_runs SET session_id = NULL, updated_at = ?
			WHERE session_id = ? AND state IN (?, ?, ?, ?)`,
			now, sessionID, StateWorking, StateReviewing, StateRevising, StateFailed)
		return err
	default:
		_, err := t.ExecContext(ctx, `UPDATE structured_stage_runs SET session_id = NULL, updated_at = ?
			WHERE issue_id = ? AND session_id IS NOT NULL AND state IN (?, ?, ?, ?)`,
			now, issueID, StateWorking, StateReviewing, StateRevising, StateFailed)
		return err
	}
}

func (s *Store) preserveStageAuthorTx(ctx context.Context, t *kernel.Tx, issueID, sessionID, now int64) error {
	var (
		rows *sql.Rows
		err  error
	)
	switch {
	case issueID > 0 && sessionID > 0:
		rows, err = t.QueryContext(ctx, `SELECT id, review_round, session_id, reflexion_json FROM structured_stage_runs
			WHERE issue_id = ? AND session_id = ? AND state IN (?, ?)`, issueID, sessionID, StateReviewing, StateFailed)
	case sessionID > 0:
		rows, err = t.QueryContext(ctx, `SELECT id, review_round, session_id, reflexion_json FROM structured_stage_runs
			WHERE session_id = ? AND state IN (?, ?)`, sessionID, StateReviewing, StateFailed)
	default:
		rows, err = t.QueryContext(ctx, `SELECT id, review_round, session_id, reflexion_json FROM structured_stage_runs
			WHERE issue_id = ? AND session_id IS NOT NULL AND state IN (?, ?)`, issueID, StateReviewing, StateFailed)
	}
	if err != nil {
		return err
	}
	return s.preserveStageAuthorRowsTx(ctx, t, rows, now)
}

func (s *Store) preserveStageAuthorRowsTx(ctx context.Context, t *kernel.Tx, rows *sql.Rows, now int64) error {
	type revRow struct {
		id      int64
		round   int
		sessID  int64
		refJSON string
	}
	var pending []revRow
	for rows.Next() {
		var r revRow
		if err := rows.Scan(&r.id, &r.round, &r.sessID, &r.refJSON); err != nil {
			_ = rows.Close()
			return err
		}
		if r.sessID > 0 {
			pending = append(pending, r)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, r := range pending {
		var ref []ReflexionEntry
		if r.refJSON != "" && r.refJSON != "[]" {
			if err := json.Unmarshal([]byte(r.refJSON), &ref); err != nil {
				return fmt.Errorf("unmarshal reflexion_json for stage %d: %w", r.id, err)
			}
		}
		if LastAuthorSession(ref) == r.sessID {
			continue
		}
		ref = append(ref, ReflexionEntry{
			Round:         r.round,
			Kind:          ReflexionKindSessionOwner,
			AuthorSession: r.sessID,
			At:            now,
		})
		out, err := json.Marshal(ref)
		if err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `UPDATE structured_stage_runs SET reflexion_json = ?, updated_at = ? WHERE id = ?`,
			string(out), now, r.id); err != nil {
			return err
		}
	}
	return nil
}

// CarryOverSessionTx migrates structured stage session ownership (and failing/
// reviewing author attribution for anti-self-reset) from an ended /clear session
// to its successor session (2525.7, WP-2679).
func (s *Store) CarryOverSessionTx(ctx context.Context, t *kernel.Tx, fromSessionID, toSessionID int64) error {
	if fromSessionID <= 0 || toSessionID <= 0 || fromSessionID == toSessionID {
		return nil
	}
	now := s.k.NowMS()
	if _, err := t.ExecContext(ctx, `UPDATE structured_stage_runs SET session_id = ?
		WHERE session_id = ? AND state IN (?, ?, ?, ?)`,
		toSessionID, fromSessionID, StateWorking, StateReviewing, StateRevising, StateFailed); err != nil {
		return err
	}
	rows, err := t.QueryContext(ctx, `SELECT id, review_round, session_id, reflexion_json FROM structured_stage_runs
		WHERE state IN (?, ?) AND (session_id = ? OR reflexion_json LIKE '%"author_session":%')`,
		StateReviewing, StateFailed, toSessionID)
	if err != nil {
		return err
	}
	type rowData struct {
		id      int64
		round   int
		sessID  sql.NullInt64
		refJSON string
	}
	var pending []rowData
	for rows.Next() {
		var r rowData
		if err := rows.Scan(&r.id, &r.round, &r.sessID, &r.refJSON); err != nil {
			_ = rows.Close()
			return err
		}
		pending = append(pending, r)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, r := range pending {
		var ref []ReflexionEntry
		if r.refJSON != "" && r.refJSON != "[]" {
			if err := json.Unmarshal([]byte(r.refJSON), &ref); err != nil {
				return fmt.Errorf("unmarshal reflexion_json for stage %d: %w", r.id, err)
			}
		}
		lastAuthor := LastAuthorSession(ref)
		migratedBinding := r.sessID.Valid && r.sessID.Int64 == toSessionID
		if !migratedBinding && lastAuthor != fromSessionID {
			continue
		}
		if lastAuthor == toSessionID {
			continue
		}
		ref = append(ref, ReflexionEntry{
			Round:         r.round,
			Kind:          ReflexionKindSessionOwner,
			AuthorSession: toSessionID,
			At:            now,
		})
		out, err := json.Marshal(ref)
		if err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `UPDATE structured_stage_runs SET reflexion_json = ? WHERE id = ?`,
			string(out), r.id); err != nil {
			return err
		}
	}
	return nil
}

// UnbindLapsedIssueTx clears session_id on working, revising, or failed stages
// of issueID when its claim lease expires. When lapsedSessionID > 0, only that
// session's binding is cleared (preserving it if seen after idleCutoff or
// waiting after waitingCutoff). When lapsedSessionID == 0 (no session on the
// lapsed claim), any non-ended session seen after strandedCutoff (or waiting
// after waitingCutoff) is preserved so a replacement session that took over
// directly via FinishStructuredStage retains full strandedIdle protection (WP-2679).
func (s *Store) UnbindLapsedIssueTx(ctx context.Context, t *kernel.Tx, issueID, lapsedSessionID, waitingCutoff, idleCutoff, strandedCutoff int64) error {
	if issueID == 0 {
		return nil
	}
	now := s.k.NowMS()
	const lapsedLiveGuard = `
		  AND (? = 0 OR session_id = ?)
		  AND NOT EXISTS (
			SELECT 1 FROM agent_sessions x
			WHERE x.id = structured_stage_runs.session_id
			  AND x.ended_at IS NULL AND x.state != 'ended'
			  AND (
				(x.state = 'waiting' AND x.last_seen_at > ?)
				OR (? > 0 AND x.last_seen_at > ?)
				OR (? = 0 AND x.last_seen_at > ?)
			  )
		  )`
	rows, err := t.QueryContext(ctx, `SELECT id, review_round, session_id, reflexion_json FROM structured_stage_runs
		WHERE issue_id = ? AND session_id IS NOT NULL AND state = ?`+lapsedLiveGuard,
		issueID, StateFailed,
		lapsedSessionID, lapsedSessionID,
		waitingCutoff, lapsedSessionID, idleCutoff, lapsedSessionID, strandedCutoff)
	if err != nil {
		return err
	}
	if err := s.preserveStageAuthorRowsTx(ctx, t, rows, now); err != nil {
		return err
	}
	_, err = t.ExecContext(ctx, `UPDATE structured_stage_runs SET session_id = NULL, updated_at = ?
		WHERE issue_id = ? AND session_id IS NOT NULL AND state IN (?, ?, ?)`+lapsedLiveGuard,
		now, issueID, StateWorking, StateRevising, StateFailed,
		lapsedSessionID, lapsedSessionID,
		waitingCutoff, lapsedSessionID, idleCutoff, lapsedSessionID, strandedCutoff)
	return err
}

// ActiveStage returns the currently active (working, reviewing, or revising)
// stage run for an issue, or nil if none is active.
func (s *Store) ActiveStage(ctx context.Context, issueID int64) (*StageRun, error) {
	return s.activeStage(ctx, s.k.DB.R, issueID)
}

// ActiveStageTx returns the currently active stage run inside an existing
// write transaction (or s.k.DB.R when t is nil).
func (s *Store) ActiveStageTx(ctx context.Context, t *kernel.Tx, issueID int64) (*StageRun, error) {
	if t == nil {
		return s.activeStage(ctx, s.k.DB.R, issueID)
	}
	return s.activeStage(ctx, t, issueID)
}

func (s *Store) activeStage(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, issueID int64) (*StageRun, error) {
	row := q.QueryRowContext(ctx, `SELECT `+stageCols+` FROM structured_stage_runs
		WHERE issue_id = ? AND state IN (?, ?, ?) ORDER BY stage_index ASC, id ASC LIMIT 1`,
		issueID, StateWorking, StateReviewing, StateRevising)
	st, err := scanStage(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return st, err
}

// StageByAuditID returns the stage run waiting on a specific code_audits.id, or nil.
func (s *Store) StageByAuditID(ctx context.Context, auditID int64) (*StageRun, error) {
	row := s.k.DB.R.QueryRowContext(ctx, `SELECT `+stageCols+` FROM structured_stage_runs
		WHERE audit_id = ? AND state = ? ORDER BY id DESC LIMIT 1`, auditID, StateReviewing)
	st, err := scanStage(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return st, err
}

// StageRunByAuditID returns the latest stage run linked to a specific
// code_audits.id, whatever its state (reviewing, revising, failed, done),
// or nil. Unlike StageByAuditID it also finds settled runs, whose audit_id
// is retained — the live author of a settled stage must still resolve.
func (s *Store) StageRunByAuditID(ctx context.Context, auditID int64) (*StageRun, error) {
	row := s.k.DB.R.QueryRowContext(ctx, `SELECT `+stageCols+` FROM structured_stage_runs
		WHERE audit_id = ? ORDER BY id DESC LIMIT 1`, auditID)
	st, err := scanStage(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return st, err
}

// ReconcilableReviewingStages returns reviewing stages whose linked code_audits
// row has already reached a terminal state, so a sweep reconciles any missed
// live events (2465.18).
func (s *Store) ReconcilableReviewingStages(ctx context.Context) ([]StageRun, error) {
	rows, err := s.k.DB.R.QueryContext(ctx, `SELECT `+prefixedStageCols+` FROM structured_stage_runs s
		JOIN code_audits a ON a.id = s.audit_id
		WHERE s.state = ? AND s.audit_id IS NOT NULL AND a.status NOT IN ('queued', 'running')
		ORDER BY s.updated_at ASC LIMIT 50`, StateReviewing)
	if err != nil {
		return nil, err
	}
	return scanStages(rows)
}

// RecoverableFailedStages returns non-ship stages currently in StateFailed on
// open (non-done, non-canceled) issues so the reconciler can route unchecked
// arbiter/infra failures to full pre-PR review instead of leaving tasks
// stranded waiting on a person. It returns every candidate: the caller decides
// which are recoverable, and a row it refuses never changes, so a LIMIT here
// would let refused rows fill the window for good.
func (s *Store) RecoverableFailedStages(ctx context.Context) ([]StageRun, error) {
	rows, err := s.k.DB.R.QueryContext(ctx, `SELECT `+prefixedStageCols+` FROM structured_stage_runs s
		JOIN issues i ON i.id = s.issue_id
		JOIN statuses st ON st.id = i.status_id
		WHERE s.state = ? AND s.stage_id != 'ship'
			AND st.category NOT IN ('done', 'canceled')
			AND s.reflexion_json LIKE '%arbiter did not complete:%' COLLATE NOCASE
			AND s.stage_index < (
				SELECT max(s3.stage_index) FROM structured_stage_runs s3
				WHERE s3.issue_id = s.issue_id
					AND ((s.decision_id IS NULL AND s3.decision_id IS NULL) OR s3.decision_id = s.decision_id)
			)
			AND s.id = (
				SELECT s2.id FROM structured_stage_runs s2
				WHERE s2.issue_id = s.issue_id AND s2.state = ?
				ORDER BY s2.id DESC LIMIT 1
			)
		ORDER BY s.updated_at ASC`, StateFailed, StateFailed)
	if err != nil {
		return nil, err
	}
	return scanStages(rows)
}

// PendingFreshStageForSession returns the next working stage (stage_index > 0)
// waiting for a clean fresh-session restart on sessionID, or nil (2465.3).
func (s *Store) PendingFreshStageForSession(ctx context.Context, sessionID int64) (*StageRun, error) {
	if sessionID <= 0 {
		return nil, nil
	}
	row := s.k.DB.R.QueryRowContext(ctx, `SELECT `+stageCols+` FROM structured_stage_runs
		WHERE session_id = ? AND state = ? AND fresh_session = 1 AND stage_index > 0
		ORDER BY updated_at DESC, id DESC LIMIT 1`, sessionID, StateWorking)
	st, err := scanStage(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return st, err
}

// ActiveWorktrees lists every active structured stage on an open issue that
// carries a worktree or branch, optionally filtered by projectID (0 = all
// projects). Excludes closed/canceled issues so finished work is swept (2465.16).
func (s *Store) ActiveWorktrees(ctx context.Context, projectID int64) ([]ActiveWorktree, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if projectID > 0 {
		rows, err = s.k.DB.R.QueryContext(ctx, `SELECT s.issue_id, p.key || '-' || i.number, s.stage_id, s.state, s.branch, s.worktree, s.project_id
			FROM structured_stage_runs s
			JOIN issues i ON i.id = s.issue_id
			JOIN statuses st ON st.id = i.status_id
			JOIN projects p ON p.id = s.project_id
			WHERE s.project_id = ? AND s.state IN (?, ?, ?) AND st.category NOT IN ('done', 'canceled')
			  AND (s.worktree != '' OR s.branch != '')
			ORDER BY s.updated_at DESC`, projectID, StateWorking, StateReviewing, StateRevising)
	} else {
		rows, err = s.k.DB.R.QueryContext(ctx, `SELECT s.issue_id, p.key || '-' || i.number, s.stage_id, s.state, s.branch, s.worktree, s.project_id
			FROM structured_stage_runs s
			JOIN issues i ON i.id = s.issue_id
			JOIN statuses st ON st.id = i.status_id
			JOIN projects p ON p.id = s.project_id
			WHERE s.state IN (?, ?, ?) AND st.category NOT IN ('done', 'canceled')
			  AND (s.worktree != '' OR s.branch != '')
			ORDER BY s.updated_at DESC`, StateWorking, StateReviewing, StateRevising)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ActiveWorktree
	for rows.Next() {
		var w ActiveWorktree
		if err := rows.Scan(&w.IssueID, &w.IssueKey, &w.StageID, &w.State, &w.Branch, &w.Worktree, &w.ProjectID); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// UpdateStage updates a StageRun row atomically, persisting review config fields
// (2465.23) and optionally enforcing expectedStates so concurrent aborts or
// duplicate audit events cannot overwrite newer transitions (2465.17).
func (s *Store) UpdateStage(ctx context.Context, actor *kernel.Actor, st StageRun, eventField string, expectedStates ...string) (bool, error) {
	now := s.k.NowMS()
	var startedMS, finishedMS any
	if st.StartedAt != nil {
		startedMS = st.StartedAt.UnixMilli()
	}
	if st.FinishedAt != nil {
		finishedMS = st.FinishedAt.UnixMilli()
	}
	updated := false
	err := s.k.Write(ctx, actor, func(t *kernel.Tx) error {
		var curState, curRefJSON string
		var curSessID sql.NullInt64
		if err := t.QueryRowContext(ctx, `SELECT state, session_id, reflexion_json FROM structured_stage_runs WHERE id = ?`, st.ID).Scan(&curState, &curSessID, &curRefJSON); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		if len(expectedStates) > 0 {
			matched := false
			for _, es := range expectedStates {
				if curState == es {
					matched = true
					break
				}
			}
			if !matched {
				return nil
			}
		}
		effectiveSess := resolveReviewingSession(curState, curSessID, st.SessionID)
		ref := make([]ReflexionEntry, len(st.Reflexion))
		copy(ref, st.Reflexion)
		if curState == StateReviewing && st.State == StateReviewing && effectiveSess == nil {
			authorSess, aerr := resolveAuthorSession(st.ID, curSessID, curRefJSON, nil)
			if aerr != nil {
				return aerr
			}
			ref = appendAuthorSession(ref, authorSess, st.ReviewRound, now)
		}
		refJSON, err := json.Marshal(ref)
		if err != nil {
			return err
		}
		res, err := t.ExecContext(ctx, `UPDATE structured_stage_runs SET
			repo = ?, state = ?, review_enabled = ?, first_review_model = ?, followup_review_model = ?,
			review_round = ?, max_rounds = ?, audit_id = ?, session_id = ?,
			branch = ?, worktree = ?, artifact_ref = ?, last_summary = ?,
			reflexion_json = ?, started_at = ?, finished_at = ?, updated_at = ?
			WHERE id = ?`,
			NormalizeRepo(st.Repo), st.State, boolInt(st.ReviewEnabled), st.FirstReviewModel, st.FollowupReviewModel,
			st.ReviewRound, st.MaxRounds, st.AuditID, effectiveSess,
			strings.TrimSpace(st.Branch), strings.TrimSpace(st.Worktree), strings.TrimSpace(st.ArtifactRef),
			strings.TrimSpace(st.LastSummary), string(refJSON), startedMS, finishedMS, now, st.ID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		updated = true
		if eventField != "" {
			t.Emit(&kernel.Event{
				Kind:      EvStageUpdated,
				ProjectID: st.ProjectID,
				IssueID:   st.IssueID,
				Field:     eventField,
				New:       st.State,
				Data:      map[string]any{"stage_id": st.StageID, "stage_run_id": st.ID, "review_round": st.ReviewRound},
			})
		}
		return nil
	})
	return updated, err
}

// BindSession records sessionID as the session working a stage, if the stage
// is still in state. It writes no other column, so a caller's stale copy of
// the stage can't undo another writer's change.
func (s *Store) BindSession(ctx context.Context, actor *kernel.Actor, st StageRun, sessionID int64, state string) error {
	return s.k.Write(ctx, actor, func(t *kernel.Tx) error {
		return s.BindSessionTx(ctx, t, st, sessionID, state)
	})
}

// TransferStageSessionTx atomically rebinds (newSessionID > 0) or unbinds
// (newSessionID == 0) a single stage row inside an existing write transaction,
// optimistically guarding (id, state, session_id) so a stale view never
// clobbers a concurrent transition or new owner. When unbinding a reviewing or
// failed row, the prior session is preserved in reflexion_json for
// anti-self-reset before session_id is cleared (WP-2679).
func (s *Store) TransferStageSessionTx(ctx context.Context, t *kernel.Tx, st StageRun, expectedSessionID, newSessionID int64) error {
	now := s.k.NowMS()
	if newSessionID > 0 {
		if st.State == StateReviewing || st.State == StateFailed {
			return nil
		}
		res, err := t.ExecContext(ctx, `UPDATE structured_stage_runs SET session_id = ?, updated_at = ?
			WHERE id = ? AND state = ? AND coalesce(session_id, 0) = ?`,
			newSessionID, now, st.ID, st.State, expectedSessionID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		t.Emit(&kernel.Event{
			Kind:      EvStageUpdated,
			ProjectID: st.ProjectID,
			IssueID:   st.IssueID,
			Field:     "bind_session",
			New:       st.State,
			Data:      map[string]any{"stage_id": st.StageID, "stage_run_id": st.ID, "review_round": st.ReviewRound},
		})
		return nil
	}
	if expectedSessionID <= 0 {
		return nil
	}
	if st.State == StateReviewing || st.State == StateFailed {
		rows, err := t.QueryContext(ctx, `SELECT id, review_round, session_id, reflexion_json FROM structured_stage_runs
			WHERE id = ? AND state = ? AND session_id = ?`, st.ID, st.State, expectedSessionID)
		if err != nil {
			return err
		}
		if err := s.preserveStageAuthorRowsTx(ctx, t, rows, now); err != nil {
			return err
		}
	}
	_, err := t.ExecContext(ctx, `UPDATE structured_stage_runs SET session_id = NULL, updated_at = ?
		WHERE id = ? AND state = ? AND session_id = ?`,
		now, st.ID, st.State, expectedSessionID)
	return err
}

// BindSessionTx records sessionID as the session working a stage inside an
// existing write transaction, if the stage is still in state (WP-2679).
func (s *Store) BindSessionTx(ctx context.Context, t *kernel.Tx, st StageRun, sessionID int64, state string) error {
	now := s.k.NowMS()
	res, err := t.ExecContext(ctx, `UPDATE structured_stage_runs SET session_id = ?, updated_at = ?
		WHERE id = ? AND state = ?`, sessionID, now, st.ID, state)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil
	}
	t.Emit(&kernel.Event{
		Kind:      EvStageUpdated,
		ProjectID: st.ProjectID,
		IssueID:   st.IssueID,
		Field:     "bind_session",
		New:       state,
		Data:      map[string]any{"stage_id": st.StageID, "stage_run_id": st.ID, "review_round": st.ReviewRound},
	})
	return nil
}

// AbortStages transitions every active, pending, failed, or skipped stage of
// the issue's latest workflow batch to aborted and records OutcomeAborted
// (2465.4). Returns any active audit IDs that should be cancelled by the caller.
func (s *Store) AbortStages(ctx context.Context, actor *kernel.Actor, projectID, issueID int64, reason string) (abortedCount int, auditIDs []int64, err error) {
	return s.abortStages(ctx, actor, projectID, issueID, reason, "aborted")
}

// AbortStagesForRestart is AbortStages for a person restarting a failed
// workflow; it emits Field "restarted" so abort wakeups don't fire before the
// new workflow batch starts.
func (s *Store) AbortStagesForRestart(ctx context.Context, actor *kernel.Actor, projectID, issueID int64, reason string) (abortedCount int, auditIDs []int64, err error) {
	return s.abortStages(ctx, actor, projectID, issueID, reason, "restarted")
}

func (s *Store) abortStages(ctx context.Context, actor *kernel.Actor, projectID, issueID int64, reason, eventField string) (abortedCount int, auditIDs []int64, err error) {
	now := s.k.NowMS()
	var decisionID int64
	err = s.k.Write(ctx, actor, func(t *kernel.Tx) error {
		var latestID int64
		var latestDec sql.NullInt64
		if err := t.QueryRowContext(ctx, `SELECT id, decision_id FROM structured_stage_runs
			WHERE issue_id = ? ORDER BY id DESC LIMIT 1`, issueID).Scan(&latestID, &latestDec); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		var rows *sql.Rows
		if latestDec.Valid {
			rows, err = t.QueryContext(ctx, `SELECT id, decision_id, audit_id, session_id, state, reflexion_json FROM structured_stage_runs
				WHERE issue_id = ? AND decision_id = ? AND state IN (?, ?, ?, ?, ?, ?, ?)`,
				issueID, latestDec.Int64, StatePending, StateWorking, StateReviewing, StateRevising, StateFailed, StateSkipped, StateFallback)
		} else {
			rows, err = t.QueryContext(ctx, `SELECT id, decision_id, audit_id, session_id, state, reflexion_json FROM structured_stage_runs
				WHERE issue_id = ? AND decision_id IS NULL AND state IN (?, ?, ?, ?, ?, ?, ?)`,
				issueID, StatePending, StateWorking, StateReviewing, StateRevising, StateFailed, StateSkipped, StateFallback)
		}
		if err != nil {
			return err
		}
		var ids []int64
		var sessionIDs []int64
		var authorSessionIDs []int64
		seenSessions := map[int64]bool{}
		seenAuthorSessions := map[int64]bool{}
		for rows.Next() {
			var id int64
			var did, aid, sid sql.NullInt64
			var stState, refJSON string
			if err := rows.Scan(&id, &did, &aid, &sid, &stState, &refJSON); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
			if did.Valid && decisionID == 0 {
				decisionID = did.Int64
			}
			if sid.Valid && sid.Int64 > 0 && !seenSessions[sid.Int64] {
				seenSessions[sid.Int64] = true
				sessionIDs = append(sessionIDs, sid.Int64)
			} else if (!sid.Valid || sid.Int64 <= 0) && refJSON != "" && refJSON != "[]" {
				var ref []ReflexionEntry
				if json.Unmarshal([]byte(refJSON), &ref) == nil {
					for i := len(ref) - 1; i >= 0; i-- {
						if aidSess := ref[i].AuthorSession; aidSess > 0 {
							if !seenAuthorSessions[aidSess] {
								seenAuthorSessions[aidSess] = true
								authorSessionIDs = append(authorSessionIDs, aidSess)
							}
							break
						}
					}
				}
			}
			if stState == StateReviewing && aid.Valid && aid.Int64 > 0 {
				auditIDs = append(auditIDs, aid.Int64)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		if len(ids) == 0 {
			return nil
		}
		for _, id := range ids {
			if _, err := t.ExecContext(ctx, `UPDATE structured_stage_runs
				SET state = ?, last_summary = CASE WHEN ? != '' THEN ? ELSE last_summary END,
				    finished_at = coalesce(finished_at, ?), updated_at = ?
				WHERE id = ?`, StateAborted, reason, reason, now, now, id); err != nil {
				return err
			}
		}
		abortedCount = len(ids)
		if decisionID > 0 {
			if err := updateDecisionOutcomeTx(ctx, t, decisionID, OutcomeAborted, 0, 0, now); err != nil {
				return err
			}
		}
		data := map[string]any{
			"aborted_stages": abortedCount,
			"stage_run_id":   latestID,
			"reason":         reason,
		}
		if len(sessionIDs) > 0 {
			data["session_ids"] = sessionIDs
		}
		if len(authorSessionIDs) > 0 {
			data["author_session_ids"] = authorSessionIDs
		}
		t.Emit(&kernel.Event{
			Kind:      EvStageUpdated,
			ProjectID: projectID,
			IssueID:   issueID,
			Field:     eventField,
			New:       StateAborted,
			Data:      data,
		})
		return nil
	})
	return abortedCount, auditIDs, err
}

const stageCols = `id, project_id, issue_id, decision_id, repo, stage_index, stage_id, stage_name, state,
	fresh_session, blind, allow_red_tests, non_diff_review, from_workflow, stage_agent, review_enabled,
	first_review_model, followup_review_model, done_condition, instructions,
	review_round, max_rounds, audit_id, session_id, branch, worktree, artifact_ref,
	last_summary, reflexion_json, started_at, finished_at, updated_at`

const prefixedStageCols = `s.id, s.project_id, s.issue_id, s.decision_id, s.repo, s.stage_index, s.stage_id, s.stage_name, s.state,
	s.fresh_session, s.blind, s.allow_red_tests, s.non_diff_review, s.from_workflow, s.stage_agent, s.review_enabled,
	s.first_review_model, s.followup_review_model, s.done_condition, s.instructions,
	s.review_round, s.max_rounds, s.audit_id, s.session_id, s.branch, s.worktree, s.artifact_ref,
	s.last_summary, s.reflexion_json, s.started_at, s.finished_at, s.updated_at`

func scanStage(sc interface{ Scan(...any) error }) (*StageRun, error) {
	var st StageRun
	var decID, audID, sessID, startMS, finMS sql.NullInt64
	var fresh, blind, red, nonDiff, fromWF, revEn int
	var refJSON string
	var updMS int64
	if err := sc.Scan(
		&st.ID, &st.ProjectID, &st.IssueID, &decID, &st.Repo, &st.StageIndex, &st.StageID, &st.StageName, &st.State,
		&fresh, &blind, &red, &nonDiff, &fromWF, &st.StageAgent, &revEn,
		&st.FirstReviewModel, &st.FollowupReviewModel, &st.DoneCondition, &st.Instructions,
		&st.ReviewRound, &st.MaxRounds, &audID, &sessID, &st.Branch, &st.Worktree, &st.ArtifactRef,
		&st.LastSummary, &refJSON, &startMS, &finMS, &updMS,
	); err != nil {
		return nil, err
	}
	st.FreshSession = fresh != 0
	st.Blind = blind != 0
	st.AllowRedTests = red != 0
	st.NonDiffReview = nonDiff != 0
	st.FromWorkflow = fromWF != 0
	st.ReviewEnabled = revEn != 0
	if decID.Valid {
		v := decID.Int64
		st.DecisionID = &v
	}
	if audID.Valid {
		v := audID.Int64
		st.AuditID = &v
	}
	if sessID.Valid {
		v := sessID.Int64
		st.SessionID = &v
	}
	if startMS.Valid {
		t := time.UnixMilli(startMS.Int64).UTC()
		st.StartedAt = &t
	}
	if finMS.Valid {
		t := time.UnixMilli(finMS.Int64).UTC()
		st.FinishedAt = &t
	}
	st.UpdatedAt = time.UnixMilli(updMS).UTC()
	if refJSON != "" && refJSON != "[]" {
		_ = json.Unmarshal([]byte(refJSON), &st.Reflexion)
	}
	return &st, nil
}

func scanStages(rows *sql.Rows) ([]StageRun, error) {
	defer rows.Close()
	out := []StageRun{}
	for rows.Next() {
		st, err := scanStage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *st)
	}
	return out, rows.Err()
}

func scanDecision(sc interface{ Scan(...any) error }) (*StrategyDecision, error) {
	var d StrategyDecision
	var sigJSON, reasonJSON string
	var decMS int64
	var compMS sql.NullInt64
	if err := sc.Scan(&d.ID, &d.ProjectID, &d.IssueID, &d.IssueKey, &d.Repo, &d.Strategy, &d.RiskScore,
		&sigJSON, &reasonJSON, &d.OverrideBy, &d.Outcome, &d.ReviewRounds, &d.FindingsTotal, &decMS, &compMS); err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(sigJSON), &d.Signals)
	_ = json.Unmarshal([]byte(reasonJSON), &d.Reasons)
	d.DecidedAt = time.UnixMilli(decMS).UTC()
	if compMS.Valid {
		t := time.UnixMilli(compMS.Int64).UTC()
		d.CompletedAt = &t
	}
	return &d, nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
