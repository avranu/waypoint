package alignment

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
)

const settingKeyAlignment = "alignment_settings"

// Store owns the alignment tables, settings, evaluation engine, read-only
// drill, and derived telemetry report.
type Store struct {
	k    *kernel.Kernel
	deps Deps

	// sessMu serializes cooldown checks + nudge enqueue + persistence per
	// sessionID so concurrent Stop evaluations cannot both pass cooldown.
	sessMu sync.Mutex
	sess   map[int64]*sessionGate
}

type sessionGate struct {
	mu   sync.Mutex
	refs int
}

// NewStore constructs an alignment Store over kernel k and dependencies deps.
func NewStore(k *kernel.Kernel, deps Deps) *Store {
	return &Store{
		k:    k,
		deps: deps,
		sess: map[int64]*sessionGate{},
	}
}

// SetDeps updates injected dependencies (for wiring or tests after construction).
func (s *Store) SetDeps(deps Deps) { s.deps = deps }

func (s *Store) lockSession(sessionID int64) func() {
	s.sessMu.Lock()
	g := s.sess[sessionID]
	if g == nil {
		g = &sessionGate{}
		s.sess[sessionID] = g
	}
	g.refs++
	s.sessMu.Unlock()

	g.mu.Lock()
	return func() {
		g.mu.Unlock()
		s.sessMu.Lock()
		g.refs--
		if g.refs == 0 {
			delete(s.sess, sessionID)
		}
		s.sessMu.Unlock()
	}
}

// Settings loads the current alignment settings, falling back to DefaultSettings.
func (s *Store) Settings(ctx context.Context) (Settings, error) {
	return loadSettingsTx(ctx, s.k.DB.R)
}

type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func loadSettingsTx(ctx context.Context, q rowQuerier) (Settings, error) {
	cfg := DefaultSettings()
	var raw string
	err := q.QueryRowContext(ctx, `SELECT value FROM server_settings WHERE key = ?`, settingKeyAlignment).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return DefaultSettings(), nil
	}
	return normalizeSettings(cfg), nil
}

func normalizeSettings(cfg Settings) Settings {
	def := DefaultSettings()
	switch cfg.Mode {
	case ModeOff, ModeShadow, ModeNudge:
	default:
		cfg.Mode = def.Mode
	}
	if cfg.SampleRatePct < 0 {
		cfg.SampleRatePct = 0
	} else if cfg.SampleRatePct > 100 {
		cfg.SampleRatePct = 100
	}
	if cfg.Stage1Threshold <= 0 || cfg.Stage1Threshold > 1 {
		cfg.Stage1Threshold = def.Stage1Threshold
	}
	if cfg.NudgeConfidence <= 0 || cfg.NudgeConfidence > 1 {
		cfg.NudgeConfidence = def.NudgeConfidence
	}
	if cfg.MaxNudgePerHour <= 0 {
		cfg.MaxNudgePerHour = def.MaxNudgePerHour
	}
	if cfg.KindCooldownMinutes <= 0 {
		cfg.KindCooldownMinutes = def.KindCooldownMinutes
	}
	return cfg
}

func validateSettings(in Settings) error {
	switch in.Mode {
	case ModeOff, ModeShadow, ModeNudge:
	default:
		return kernel.Invalid("mode must be off, shadow, or nudge")
	}
	if in.SampleRatePct < 0 || in.SampleRatePct > 100 {
		return kernel.Invalid("sample_rate_pct must be between 0 and 100")
	}
	if in.Stage1Threshold <= 0 || in.Stage1Threshold > 1 {
		return kernel.Invalid("stage1_threshold must be in (0, 1]")
	}
	if in.NudgeConfidence <= 0 || in.NudgeConfidence > 1 {
		return kernel.Invalid("nudge_confidence must be in (0, 1]")
	}
	if in.MaxNudgePerHour < 1 || in.MaxNudgePerHour > 60 {
		return kernel.Invalid("max_nudge_per_hour must be between 1 and 60")
	}
	if in.KindCooldownMinutes < 1 || in.KindCooldownMinutes > 1440 {
		return kernel.Invalid("kind_cooldown_minutes must be between 1 and 1440")
	}
	return nil
}

// SaveSettings validates and persists alignment settings.
func (s *Store) SaveSettings(ctx context.Context, actor *kernel.Actor, in Settings) (Settings, error) {
	if err := validateSettings(in); err != nil {
		return Settings{}, err
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return Settings{}, err
	}
	err = s.k.Write(ctx, actor, func(t *kernel.Tx) error {
		_, err := t.Exec(
			`INSERT INTO server_settings(key, value) VALUES (?, ?)
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
			settingKeyAlignment, string(raw),
		)
		return err
	})
	return in, err
}

// PatchSettings merges p into the stored settings inside one write transaction.
func (s *Store) PatchSettings(ctx context.Context, actor *kernel.Actor, p SettingsPatch) (Settings, error) {
	var next Settings
	err := s.k.Write(ctx, actor, func(t *kernel.Tx) error {
		cur, err := loadSettingsTx(ctx, t.Tx)
		if err != nil {
			return err
		}
		next = cur
		if p.Mode != nil {
			next.Mode = *p.Mode
		}
		if p.SampleRatePct != nil {
			next.SampleRatePct = *p.SampleRatePct
		}
		if p.Stage1Threshold != nil {
			next.Stage1Threshold = *p.Stage1Threshold
		}
		if p.NudgeConfidence != nil {
			next.NudgeConfidence = *p.NudgeConfidence
		}
		if p.AllowPaidDecider != nil {
			next.AllowPaidDecider = *p.AllowPaidDecider
		}
		if p.MaxNudgePerHour != nil {
			next.MaxNudgePerHour = *p.MaxNudgePerHour
		}
		if p.KindCooldownMinutes != nil {
			next.KindCooldownMinutes = *p.KindCooldownMinutes
		}
		if err := validateSettings(next); err != nil {
			return err
		}
		raw, err := json.Marshal(next)
		if err != nil {
			return err
		}
		_, err = t.Exec(
			`INSERT INTO server_settings(key, value) VALUES (?, ?)
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
			settingKeyAlignment, string(raw),
		)
		return err
	})
	return next, err
}

// RecordFeedback persists a human reviewer's label on an alignment run.
func (s *Store) RecordFeedback(ctx context.Context, actor *kernel.Actor, in FeedbackInput) error {
	if in.RunID <= 0 {
		return kernel.Invalid("run_id is required")
	}
	switch in.Feedback {
	case FeedbackHelpful, FeedbackFalsePositive, FeedbackMissed:
	default:
		return kernel.Invalid("feedback must be helpful, false_positive, or missed")
	}
	var by *int64
	if actor != nil && actor.ID() > 0 {
		id := actor.ID()
		by = &id
	}
	nowMS := s.k.NowMS()
	return s.k.Write(ctx, actor, func(t *kernel.Tx) error {
		res, err := t.Exec(
			`UPDATE alignment_runs
			 SET human_feedback = ?, human_feedback_note = ?, human_feedback_by = ?, human_feedback_at = ?
			 WHERE id = ?`,
			in.Feedback, truncateRunes(in.Note, 500), by, nowMS, in.RunID,
		)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return kernel.ErrNotFound
		}
		return nil
	})
}

const runCols = `id, session_id, issue_id, project_id, trigger_event, agent_id, turn_hash, mode,
	prefilter_triggers, deterministic_findings,
	stage1_ran, stage1_backend, stage1_model, stage1_paid, stage1_escalated,
	stage1_tokens_in, stage1_tokens_out, stage1_ms,
	stage2_ran, stage2_model, stage2_paid, stage2_confirmed, stage2_suppressed, stage2_suppression_reason,
	stage2_tokens_in, stage2_tokens_out, stage2_ms,
	verdict, kind, confidence, nudge_text, message_id,
	human_feedback, human_feedback_note, human_feedback_by, human_feedback_at,
	error, created_at`

func scanRun(sc interface{ Scan(...any) error }) (*RunRecord, error) {
	var (
		r                            RunRecord
		sessID, issueID, projID      sql.NullInt64
		msgID, fbBy, fbAt            sql.NullInt64
		prefRaw, detRaw              string
		s1Ran, s1Paid, s1Esc         int
		s2Ran, s2Paid, s2Conf, s2Sup int
	)
	err := sc.Scan(
		&r.ID, &sessID, &issueID, &projID, &r.TriggerEvent, &r.AgentID, &r.TurnHash, &r.Mode,
		&prefRaw, &detRaw,
		&s1Ran, &r.Stage1Backend, &r.Stage1Model, &s1Paid, &s1Esc,
		&r.Stage1TokensIn, &r.Stage1TokensOut, &r.Stage1MS,
		&s2Ran, &r.Stage2Model, &s2Paid, &s2Conf, &s2Sup, &r.Stage2SuppressionReason,
		&r.Stage2TokensIn, &r.Stage2TokensOut, &r.Stage2MS,
		&r.Verdict, &r.Kind, &r.Confidence, &r.NudgeText, &msgID,
		&r.HumanFeedback, &r.HumanFeedbackNote, &fbBy, &fbAt,
		&r.Error, &r.CreatedAt,
	)
	if err != nil {
		return nil, err
	}
	if sessID.Valid {
		v := sessID.Int64
		r.SessionID = &v
	}
	if issueID.Valid {
		v := issueID.Int64
		r.IssueID = &v
	}
	if projID.Valid {
		v := projID.Int64
		r.ProjectID = &v
	}
	if msgID.Valid {
		v := msgID.Int64
		r.MessageID = &v
	}
	if fbBy.Valid {
		v := fbBy.Int64
		r.HumanFeedbackBy = &v
	}
	if fbAt.Valid {
		v := fbAt.Int64
		r.HumanFeedbackAt = &v
	}
	r.Stage1Ran = s1Ran != 0
	r.Stage1Paid = s1Paid != 0
	r.Stage1Escalated = s1Esc != 0
	r.Stage2Ran = s2Ran != 0
	r.Stage2Paid = s2Paid != 0
	r.Stage2Confirmed = s2Conf != 0
	r.Stage2Suppressed = s2Sup != 0
	_ = json.Unmarshal([]byte(prefRaw), &r.PrefilterTriggers)
	_ = json.Unmarshal([]byte(detRaw), &r.DeterministicFindings)
	r.PrefilterTriggers = nonNilStrings(r.PrefilterTriggers)
	r.DeterministicFindings = nonNilDet(r.DeterministicFindings)
	return &r, nil
}

func (s *Store) findExistingTurnRun(ctx context.Context, sessionID int64, trigger, agentID, turnHash string) (*RunRecord, error) {
	row := s.k.DB.R.QueryRowContext(ctx,
		`SELECT `+runCols+` FROM alignment_runs
		 WHERE session_id = ? AND trigger_event = ? AND agent_id = ? AND turn_hash = ?
		   AND verdict != ?
		 LIMIT 1`,
		sessionID, trigger, agentID, turnHash, VerdictError,
	)
	r, err := scanRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return r, err
}

func (s *Store) checkCooldown(ctx context.Context, sessionID int64, kind string, cfg Settings, nowMS int64) (bool, string, error) {
	// In nudge mode, only actual delivered nudges count toward cooldowns so
	// earlier shadow_flag runs never suppress real nudges after opting in.
	// In shadow mode, count both shadow_flag and nudged so shadow telemetry
	// mirrors nudge rate-limiting accurately.
	kindWindowMS := int64(cfg.KindCooldownMinutes) * 60 * 1000
	const hourMS = int64(60 * 60 * 1000)

	var kindCount, hourCount int
	if cfg.Mode == ModeNudge {
		if err := s.k.DB.R.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM alignment_runs
			 WHERE session_id = ? AND kind = ? AND verdict = ? AND created_at >= ?`,
			sessionID, kind, VerdictNudged, nowMS-kindWindowMS,
		).Scan(&kindCount); err != nil {
			return false, "", err
		}
		if kindCount > 0 {
			return true, fmt.Sprintf("cooldown_kind_%dm", cfg.KindCooldownMinutes), nil
		}
		if err := s.k.DB.R.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM alignment_runs
			 WHERE session_id = ? AND verdict = ? AND created_at >= ?`,
			sessionID, VerdictNudged, nowMS-hourMS,
		).Scan(&hourCount); err != nil {
			return false, "", err
		}
	} else {
		if err := s.k.DB.R.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM alignment_runs
			 WHERE session_id = ? AND kind = ? AND verdict IN (?, ?) AND created_at >= ?`,
			sessionID, kind, VerdictShadowFlag, VerdictNudged, nowMS-kindWindowMS,
		).Scan(&kindCount); err != nil {
			return false, "", err
		}
		if kindCount > 0 {
			return true, fmt.Sprintf("cooldown_kind_%dm", cfg.KindCooldownMinutes), nil
		}
		if err := s.k.DB.R.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM alignment_runs
			 WHERE session_id = ? AND verdict IN (?, ?) AND created_at >= ?`,
			sessionID, VerdictShadowFlag, VerdictNudged, nowMS-hourMS,
		).Scan(&hourCount); err != nil {
			return false, "", err
		}
	}
	if hourCount >= cfg.MaxNudgePerHour {
		return true, fmt.Sprintf("cooldown_hourly_cap_%d", cfg.MaxNudgePerHour), nil
	}
	return false, "", nil
}

func (s *Store) persistRun(ctx context.Context, run *RunRecord) (*RunRecord, error) {
	prefJSON, _ := json.Marshal(nonNilStrings(run.PrefilterTriggers))
	detJSON, _ := json.Marshal(nonNilDet(run.DeterministicFindings))

	var insertedID int64
	err := s.k.Write(ctx, nil, func(t *kernel.Tx) error {
		res, err := t.Exec(
			`INSERT INTO alignment_runs (
				session_id, issue_id, project_id, trigger_event, agent_id, turn_hash, mode,
				prefilter_triggers, deterministic_findings,
				stage1_ran, stage1_backend, stage1_model, stage1_paid, stage1_escalated,
				stage1_tokens_in, stage1_tokens_out, stage1_ms,
				stage2_ran, stage2_model, stage2_paid, stage2_confirmed, stage2_suppressed, stage2_suppression_reason,
				stage2_tokens_in, stage2_tokens_out, stage2_ms,
				verdict, kind, confidence, nudge_text, message_id,
				error, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(session_id, trigger_event, agent_id, turn_hash)
			WHERE session_id IS NOT NULL AND turn_hash != '' AND verdict != 'error' DO NOTHING`,
			run.SessionID, run.IssueID, run.ProjectID, run.TriggerEvent, run.AgentID, run.TurnHash, run.Mode,
			string(prefJSON), string(detJSON),
			boolInt(run.Stage1Ran), run.Stage1Backend, run.Stage1Model, boolInt(run.Stage1Paid), boolInt(run.Stage1Escalated),
			run.Stage1TokensIn, run.Stage1TokensOut, run.Stage1MS,
			boolInt(run.Stage2Ran), run.Stage2Model, boolInt(run.Stage2Paid), boolInt(run.Stage2Confirmed), boolInt(run.Stage2Suppressed), run.Stage2SuppressionReason,
			run.Stage2TokensIn, run.Stage2TokensOut, run.Stage2MS,
			run.Verdict, run.Kind, run.Confidence, run.NudgeText, run.MessageID,
			run.Error, run.CreatedAt,
		)
		if err != nil {
			return err
		}
		aff, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if aff == 0 {
			return nil
		}
		id, err := res.LastInsertId()
		if err != nil {
			return err
		}
		insertedID = id
		for i := range run.Signals {
			sig := &run.Signals[i]
			sig.RunID = id
			if _, err := t.Exec(
				`INSERT INTO alignment_signals (run_id, source, name, score, threshold, triggered, detail)
				 VALUES (?, ?, ?, ?, ?, ?, ?)`,
				id, sig.Source, sig.Name, sig.Score, sig.Threshold, boolInt(sig.Triggered), sig.Detail,
			); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if insertedID == 0 && run.SessionID != nil && run.TurnHash != "" {
		existing, ferr := s.findExistingTurnRun(ctx, *run.SessionID, run.TriggerEvent, run.AgentID, run.TurnHash)
		if ferr == nil && existing != nil {
			return existing, nil
		}
	}
	run.ID = insertedID
	return run, nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
