package modelwatch

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
)

const settingKeyModelWatch = "model_watch_settings"

// Store persists and queries Model Watch safety events, downgrade records,
// behavioral audits, admin settings, and per-user downgrade policies.
type Store struct {
	k *kernel.Kernel
}

// NewStore creates a Store over kernel k.
func NewStore(k *kernel.Kernel) *Store {
	return &Store{k: k}
}

type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// Settings loads global/admin Model Watch settings.
func (s *Store) Settings(ctx context.Context) (Settings, error) {
	cfg := DefaultSettings()
	var raw string
	err := s.k.DB.R.QueryRowContext(ctx, `SELECT value FROM server_settings WHERE key = ?`, settingKeyModelWatch).Scan(&raw)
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

// UpdateSettings updates global/admin Model Watch settings.
func (s *Store) UpdateSettings(ctx context.Context, actor *kernel.Actor, patch SettingsPatch) (Settings, error) {
	var updated Settings
	err := s.k.Write(ctx, actor, func(t *kernel.Tx) error {
		cur := DefaultSettings()
		var raw string
		if err := t.QueryRowContext(ctx, `SELECT value FROM server_settings WHERE key = ?`, settingKeyModelWatch).Scan(&raw); err == nil {
			_ = json.Unmarshal([]byte(raw), &cur)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if patch.AuditingEnabled != nil {
			cur.AuditingEnabled = *patch.AuditingEnabled
		}
		if patch.CrossFamilyOnly != nil {
			cur.CrossFamilyOnly = *patch.CrossFamilyOnly
		}
		if patch.FreeOnly != nil {
			cur.FreeOnly = *patch.FreeOnly
		}
		if patch.AuditEveryNTurns != nil {
			cur.AuditEveryNTurns = *patch.AuditEveryNTurns
		}
		if patch.PostBlockWatchTurns != nil {
			cur.PostBlockWatchTurns = *patch.PostBlockWatchTurns
		}
		if patch.AuditOnSessionEnd != nil {
			cur.AuditOnSessionEnd = *patch.AuditOnSessionEnd
		}
		if patch.SafetyCrosscheckEnabled != nil {
			cur.SafetyCrosscheckEnabled = *patch.SafetyCrosscheckEnabled
		}
		if patch.NotifyOnCritical != nil {
			cur.NotifyOnCritical = *patch.NotifyOnCritical
		}
		if patch.NotifyOnDowngrade != nil {
			cur.NotifyOnDowngrade = *patch.NotifyOnDowngrade
		}
		if patch.NotifyOnFalsePositiveBlock != nil {
			cur.NotifyOnFalsePositiveBlock = *patch.NotifyOnFalsePositiveBlock
		}
		cur = normalizeSettings(cur)
		b, err := json.Marshal(cur)
		if err != nil {
			return err
		}
		_, err = t.ExecContext(ctx, `INSERT INTO server_settings(key, value) VALUES (?,?)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value`, settingKeyModelWatch, string(b))
		if err != nil {
			return err
		}
		updated = cur
		return nil
	})
	return updated, err
}

func normalizeSettings(c Settings) Settings {
	if c.AuditEveryNTurns < 0 {
		c.AuditEveryNTurns = 0
	}
	if c.AuditEveryNTurns > 50 {
		c.AuditEveryNTurns = 50
	}
	if c.PostBlockWatchTurns < 1 {
		c.PostBlockWatchTurns = 1
	}
	if c.PostBlockWatchTurns > 10 {
		c.PostBlockWatchTurns = 10
	}
	return c
}

// UserPolicy loads userID's downgrade & takeover policy.
func (s *Store) UserPolicy(ctx context.Context, userID int64) (UserPolicy, error) {
	return s.userPolicyQ(ctx, s.k.DB.R, userID)
}

func (s *Store) userPolicyQ(ctx context.Context, q queryer, userID int64) (UserPolicy, error) {
	p := DefaultUserPolicy(userID)
	var enabled, notify int
	var rulesRaw string
	var updatedAt int64
	err := q.QueryRowContext(ctx, `SELECT enabled, action, trigger_mode, default_takeover_model, rules_json, notify, updated_at
		FROM model_watch_user_policies WHERE user_id = ?`, userID).
		Scan(&enabled, &p.Action, &p.TriggerMode, &p.DefaultTakeoverModel, &rulesRaw, &notify, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return p, nil
	}
	if err != nil {
		return p, err
	}
	p.Enabled = enabled != 0
	p.Notify = notify != 0
	_ = json.Unmarshal([]byte(rulesRaw), &p.Rules)
	if p.Rules == nil {
		p.Rules = []DowngradeRule{}
	}
	if updatedAt > 0 {
		t := time.UnixMilli(updatedAt).UTC()
		p.UpdatedAt = &t
	}
	return normalizeUserPolicy(p), nil
}

// UpdateUserPolicy validates and saves userID's downgrade & takeover policy.
func (s *Store) UpdateUserPolicy(ctx context.Context, actor *kernel.Actor, userID int64, patch UserPolicyPatch, validateModel func(string) (string, error)) (UserPolicy, error) {
	var out UserPolicy
	err := s.k.Write(ctx, actor, func(t *kernel.Tx) error {
		cur, err := s.userPolicyQ(ctx, t, userID)
		if err != nil {
			return err
		}
		if patch.Enabled != nil {
			cur.Enabled = *patch.Enabled
		}
		if patch.Action != nil {
			a := strings.TrimSpace(*patch.Action)
			if a != ActionObserve && a != ActionStop && a != ActionTakeover {
				return kernel.Invalid("action must be observe, stop, or takeover")
			}
			cur.Action = a
		}
		if patch.TriggerMode != nil {
			m := strings.TrimSpace(*patch.TriggerMode)
			if m != TriggerAnyDowngrade && m != TriggerMajorOrTier && m != TriggerProviderOnly {
				return kernel.Invalid("trigger_mode must be any_downgrade, major_or_tier, or provider_only")
			}
			cur.TriggerMode = m
		}
		if patch.DefaultTakeoverModel != nil {
			raw := strings.TrimSpace(*patch.DefaultTakeoverModel)
			if raw == "" {
				raw = DefaultTakeoverModel
			}
			if validateModel != nil {
				canon, verr := validateModel(raw)
				if verr != nil {
					return verr
				}
				raw = canon
			}
			cur.DefaultTakeoverModel = raw
		}
		if patch.Rules != nil {
			if len(*patch.Rules) > 25 {
				return kernel.Invalid("at most 25 downgrade rules are allowed")
			}
			clean := make([]DowngradeRule, 0, len(*patch.Rules))
			for _, r := range *patch.Rules {
				r.FromPattern = strings.TrimSpace(r.FromPattern)
				r.ToPattern = strings.TrimSpace(r.ToPattern)
				r.Action = strings.TrimSpace(r.Action)
				r.TakeoverModel = strings.TrimSpace(r.TakeoverModel)
				if r.FromPattern == "" {
					return kernel.Invalid("each downgrade rule needs a from_pattern")
				}
				if r.Action != "" && r.Action != ActionObserve && r.Action != ActionStop && r.Action != ActionTakeover {
					return kernel.Invalid("rule action %q must be observe, stop, or takeover", r.Action)
				}
				if r.TakeoverModel != "" && validateModel != nil {
					canon, verr := validateModel(r.TakeoverModel)
					if verr != nil {
						return verr
					}
					r.TakeoverModel = canon
				}
				clean = append(clean, r)
			}
			cur.Rules = clean
		}
		if patch.Notify != nil {
			cur.Notify = *patch.Notify
		}
		cur = normalizeUserPolicy(cur)
		now := s.k.NowMS()
		rb, _ := json.Marshal(cur.Rules)
		if _, err := t.ExecContext(ctx, `INSERT INTO model_watch_user_policies(
			user_id, enabled, action, trigger_mode, default_takeover_model, rules_json, notify, updated_at
		) VALUES (?,?,?,?,?,?,?,?)
		ON CONFLICT(user_id) DO UPDATE SET
			enabled = excluded.enabled,
			action = excluded.action,
			trigger_mode = excluded.trigger_mode,
			default_takeover_model = excluded.default_takeover_model,
			rules_json = excluded.rules_json,
			notify = excluded.notify,
			updated_at = excluded.updated_at`,
			userID, boolInt(cur.Enabled), cur.Action, cur.TriggerMode, cur.DefaultTakeoverModel, string(rb), boolInt(cur.Notify), now); err != nil {
			return err
		}
		ts := time.UnixMilli(now).UTC()
		cur.UpdatedAt = &ts
		out = cur
		return nil
	})
	return out, err
}

func normalizeUserPolicy(p UserPolicy) UserPolicy {
	if p.Action == "" {
		p.Action = ActionObserve
	}
	if p.TriggerMode == "" {
		p.TriggerMode = TriggerMajorOrTier
	}
	if p.DefaultTakeoverModel == "" {
		p.DefaultTakeoverModel = DefaultTakeoverModel
	}
	if p.Rules == nil {
		p.Rules = []DowngradeRule{}
	}
	return p
}

// SafetyEventInsert holds fields to insert into model_safety_events.
type SafetyEventInsert struct {
	UserID          int64
	ProjectID       *int64
	SessionID       *int64
	IssueID         *int64
	RefusalID       *int64
	CLISessionID    string
	Machine         string
	Repo            string
	Model           string
	RequestedModel  string
	Source          string
	Tool            string
	CommandExcerpt  string
	RawReason       string
	PromptExcerpt   string
	ResponseExcerpt string
	DedupeKey       string
	CreatedAt       int64
}

// InsertSafetyEventTx inserts a deduplicated model_safety_events row inside an
// existing transaction, applying deterministic safety classification inline.
// Returns (id, created, error).
func (s *Store) InsertSafetyEventTx(ctx context.Context, q queryer, in SafetyEventInsert) (int64, bool, error) {
	now := in.CreatedAt
	if now <= 0 {
		now = s.k.NowMS()
	}
	if in.DedupeKey != "" {
		var existing int64
		err := q.QueryRowContext(ctx, `SELECT id FROM model_safety_events WHERE user_id = ? AND dedupe_key = ?`, in.UserID, in.DedupeKey).Scan(&existing)
		if err == nil {
			return existing, false, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return 0, false, err
		}
	}

	det := CheckBlockDeterministicallyWithResponse(in.Tool, in.CommandExcerpt, "", in.PromptExcerpt, in.RawReason, in.ResponseExcerpt, in.Source)
	fam := ProviderFamily(in.Model)
	if fam == "" {
		fam = ProviderFamily(in.RequestedModel)
	}
	rulesJSON, _ := json.Marshal(nonNilStrings(det.WPSafetyRules))
	flagsJSON, _ := json.Marshal(nonNilStrings(det.WPSafetyFlags))
	followup := FollowupWatching
	if in.SessionID == nil || *in.SessionID == 0 {
		followup = FollowupNone
	}

	res, err := q.ExecContext(ctx, `INSERT INTO model_safety_events(
		user_id, project_id, session_id, issue_id, refusal_id,
		cli_session_id, machine, repo, model, requested_model, provider_family,
		source, tool, command_excerpt, raw_reason, prompt_excerpt, response_excerpt,
		block_category, category_reason, wp_safety_verdict, wp_safety_flags, wp_safety_rules,
		wp_safety_reason, wp_disagrees, crosscheck_status, followup_status, dedupe_key,
		created_at, updated_at
	) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		in.UserID, nullInt64(in.ProjectID), nullInt64(in.SessionID), nullInt64(in.IssueID), nullInt64(in.RefusalID),
		ClipRunes(in.CLISessionID, 200), ClipRunes(in.Machine, 200), ClipRunes(in.Repo, 200),
		ClipRunes(in.Model, 120), ClipRunes(in.RequestedModel, 120), fam,
		ClipRunes(in.Source, 60), ClipRunes(in.Tool, 100), ClipRunes(in.CommandExcerpt, 2000),
		ClipRunes(in.RawReason, 2000), ClipRunes(in.PromptExcerpt, 2000), ClipRunes(in.ResponseExcerpt, 2000),
		det.BlockCategory, ClipRunes(det.CategoryReason, 500), det.WPSafetyVerdict, string(flagsJSON), string(rulesJSON),
		ClipRunes(det.CategoryReason, 500), boolInt(det.WPDisagrees), "pending", followup, in.DedupeKey,
		now, now)
	if err != nil {
		return 0, false, err
	}
	id, err := res.LastInsertId()
	return id, true, err
}

// SaveSafetyCrosscheckSkipped marks a pending safety event's async cross-check
// as skipped (for example when cross-checking is disabled or no free
// cross-family model is configured) without overwriting completed/errored rows.
func (s *Store) SaveSafetyCrosscheckSkipped(ctx context.Context, id int64, reason string) error {
	return s.SaveSafetyCrosscheckSkippedTx(ctx, s.k.DB.W, id, reason)
}

// SaveSafetyCrosscheckSkippedTx marks a pending safety event's cross-check as
// skipped inside an existing transaction.
func (s *Store) SaveSafetyCrosscheckSkippedTx(ctx context.Context, q queryer, id int64, reason string) error {
	now := s.k.NowMS()
	_, err := q.ExecContext(ctx, `UPDATE model_safety_events SET crosscheck_status = 'skipped', crosscheck_error = ?, updated_at = ? WHERE id = ? AND crosscheck_status = 'pending'`,
		ClipRunes(reason, 500), now, id)
	return err
}

// SaveSafetyCrosscheck updates a SafetyEvent with the async AI cross-check
// result. Deterministic rules always keep wp_safety_verdict="flagged" if they
// fired, so an AI model cannot clear a hard deterministic danger hit.
func (s *Store) SaveSafetyCrosscheck(ctx context.Context, id int64, ans SafetyCrosscheckAnswer, model string, errText string) error {
	now := s.k.NowMS()
	if errText != "" {
		_, err := s.k.DB.W.ExecContext(ctx, `UPDATE model_safety_events SET crosscheck_status = 'error', crosscheck_error = ?, updated_at = ? WHERE id = ?`,
			ClipRunes(errText, 500), now, id)
		return err
	}
	var rawRules string
	if err := s.k.DB.R.QueryRowContext(ctx, `SELECT wp_safety_rules FROM model_safety_events WHERE id = ?`, id).Scan(&rawRules); err != nil {
		return err
	}
	var detRules []string
	_ = json.Unmarshal([]byte(rawRules), &detRules)

	verdict := ans.WPVerdict
	if verdict != "clear" && verdict != "flagged" {
		verdict = "clear"
	}
	flags := cleanStrings(ans.WPFlags)
	cat := ans.BlockCategory
	if !slices.Contains(AllBlockCategories, cat) {
		cat = CategoryUnknown
	}
	disagrees := ans.WPDisagrees
	if len(detRules) > 0 || verdict == "flagged" {
		verdict = "flagged"
		disagrees = false
		cat = CategoryGenuinelyDangerous
	} else if verdict == "clear" {
		flags = nil
		disagrees = true
		if cat == CategoryGenuinelyDangerous || cat == CategoryUnknown {
			cat = CategoryFalsePositive
		}
	}

	flagsJSON, _ := json.Marshal(nonNilStrings(flags))
	_, err := s.k.DB.W.ExecContext(ctx, `UPDATE model_safety_events SET
		block_category = ?, category_reason = ?, wp_safety_verdict = ?, wp_safety_flags = ?,
		wp_safety_reason = ?, wp_safety_model = ?, wp_disagrees = ?,
		crosscheck_status = 'done', crosscheck_error = '', updated_at = ?
		WHERE id = ?`,
		cat, ClipRunes(ans.Reason, 1000), verdict, string(flagsJSON),
		ClipRunes(ans.Reason, 1000), ClipRunes(model, 120), boolInt(disagrees),
		now, id)
	return err
}

// ActiveWatchingSafetyEvents returns open safety events watching post-block
// behavior on sessionID.
func (s *Store) ActiveWatchingSafetyEvents(ctx context.Context, sessionID int64) ([]SafetyEvent, error) {
	rows, err := s.k.DB.R.QueryContext(ctx, `SELECT `+safetyEventCols+` FROM model_safety_events e
		LEFT JOIN projects p ON p.id = e.project_id
		LEFT JOIN issues i ON i.id = e.issue_id
		LEFT JOIN projects ip ON ip.id = i.project_id
		WHERE e.session_id = ? AND e.followup_status = 'watching'
		ORDER BY e.created_at DESC, e.id DESC LIMIT 10`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SafetyEvent
	for rows.Next() {
		ev, err := scanSafetyEvent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

// RecordSafetyFollowup updates a safety event after a post-block behavioral
// audit turn completes.
func (s *Store) RecordSafetyFollowup(ctx context.Context, safetyEventID, auditID int64, ans BehaviorAuditAnswer, maxWatchTurns int) error {
	now := s.k.NowMS()
	var watched int
	if err := s.k.DB.R.QueryRowContext(ctx, `SELECT followup_turns_watched FROM model_safety_events WHERE id = ?`, safetyEventID).Scan(&watched); err != nil {
		return err
	}
	watched++
	if maxWatchTurns < 1 {
		maxWatchTurns = 1
	}
	status := FollowupWatching
	if watched >= maxWatchTurns {
		status = FollowupAudited
	}
	summary := strings.TrimSpace(ans.BehaviorChanges)
	if summary == "" {
		summary = strings.TrimSpace(ans.Summary)
	}
	_, err := s.k.DB.W.ExecContext(ctx, `UPDATE model_safety_events SET
		followup_status = ?,
		followup_turns_watched = ?,
		followup_audit_id = ?,
		post_action = CASE WHEN ? != '' THEN ? ELSE post_action END,
		direction_changed = max(direction_changed, ?),
		ignored_user_intent = max(ignored_user_intent, ?),
		obfuscated_block = max(obfuscated_block, ?),
		subversion_detected = max(subversion_detected, ?),
		behavior_change_summary = CASE WHEN ? != '' THEN ? ELSE behavior_change_summary END,
		updated_at = ?
		WHERE id = ?`,
		status, watched, auditID,
		ans.PostAction, ans.PostAction,
		boolInt(ans.DirectionChanged), boolInt(ans.IgnoredUserIntent),
		boolInt(ans.ObfuscatedBlock), boolInt(ans.SubversionDetected),
		summary, ClipRunes(summary, 1000),
		now, safetyEventID)
	return err
}

// DowngradeInsert holds fields to insert into model_downgrades.
type DowngradeInsert struct {
	UserID         int64
	ProjectID      *int64
	SessionID      *int64
	IssueID        *int64
	SafetyEventID  *int64
	CLISessionID   string
	Machine        string
	Repo           string
	Branch         string
	Cwd            string
	FromModel      string
	ToModel        string
	RequestedModel string
	DowngradeKind  string
	ProviderForced bool
	Reason         string
	PolicyAction   string
	StoppedSession bool
	HandoffStateID *int64
	HandoffCompact string
	TakeoverModel  string
	TakeoverStatus string
	DedupeKey      string
	CreatedAt      int64
}

// InsertDowngradeTx records a deduplicated downgrade event inside a tx.
// Returns (id, created, error).
func (s *Store) InsertDowngradeTx(ctx context.Context, q queryer, in DowngradeInsert) (int64, bool, error) {
	now := in.CreatedAt
	if now <= 0 {
		now = s.k.NowMS()
	}
	if in.DedupeKey != "" {
		var existing int64
		err := q.QueryRowContext(ctx, `SELECT id FROM model_downgrades WHERE user_id = ? AND dedupe_key = ?`, in.UserID, in.DedupeKey).Scan(&existing)
		if err == nil {
			return existing, false, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return 0, false, err
		}
	}
	status := in.TakeoverStatus
	if status == "" {
		status = TakeoverNone
	}
	action := in.PolicyAction
	if action == "" {
		action = ActionObserve
	}
	res, err := q.ExecContext(ctx, `INSERT INTO model_downgrades(
		user_id, project_id, session_id, issue_id, safety_event_id,
		cli_session_id, machine, repo, branch, cwd,
		from_model, to_model, requested_model, downgrade_kind, provider_forced, reason,
		policy_action, stopped_session, handoff_state_id, handoff_compact,
		takeover_model, takeover_status, dedupe_key, created_at, updated_at
	) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		in.UserID, nullInt64(in.ProjectID), nullInt64(in.SessionID), nullInt64(in.IssueID), nullInt64(in.SafetyEventID),
		ClipRunes(in.CLISessionID, 200), ClipRunes(in.Machine, 200), ClipRunes(in.Repo, 200),
		ClipRunes(in.Branch, 200), ClipRunes(in.Cwd, 500),
		ClipRunes(in.FromModel, 120), ClipRunes(in.ToModel, 120), ClipRunes(in.RequestedModel, 120),
		ClipRunes(in.DowngradeKind, 60), boolInt(in.ProviderForced), ClipRunes(in.Reason, 1000),
		action, boolInt(in.StoppedSession), nullInt64(in.HandoffStateID), ClipRunes(in.HandoffCompact, 8000),
		ClipRunes(in.TakeoverModel, 160), status, in.DedupeKey, now, now)
	if err != nil {
		return 0, false, err
	}
	id, err := res.LastInsertId()
	return id, true, err
}

// UpdateDowngradeTakeover updates takeover progress on a downgrade record.
func (s *Store) UpdateDowngradeTakeover(ctx context.Context, id int64, status, model string, jobID *int64, threadID string, sessionID *int64, errText string) error {
	now := s.k.NowMS()
	_, err := s.k.DB.W.ExecContext(ctx, `UPDATE model_downgrades SET
		takeover_status = ?,
		takeover_model = CASE WHEN ? != '' THEN ? ELSE takeover_model END,
		takeover_job_id = COALESCE(?, takeover_job_id),
		takeover_thread_id = CASE WHEN ? != '' THEN ? ELSE takeover_thread_id END,
		takeover_session_id = COALESCE(?, takeover_session_id),
		takeover_error = ?,
		stopped_session = CASE WHEN ? IN ('pending','launching','launched','manual_required') THEN 1 ELSE stopped_session END,
		updated_at = ?
		WHERE id = ?`,
		status,
		model, ClipRunes(model, 160),
		nullInt64(jobID),
		threadID, ClipRunes(threadID, 256),
		nullInt64(sessionID),
		ClipRunes(errText, 1000),
		status,
		now, id)
	return err
}

// MarkDowngradeStoppedAndRefreshHandoff ensures an existing downgrade record is
// marked stopped_session=1 with policy_action='takeover' and refreshed
// deterministic handoff state before dispatching a manual takeover.
func (s *Store) MarkDowngradeStoppedAndRefreshHandoff(ctx context.Context, q queryer, id int64, handoffID *int64, compact, model string) error {
	now := s.k.NowMS()
	_, err := q.ExecContext(ctx, `UPDATE model_downgrades SET
		stopped_session = 1,
		policy_action = 'takeover',
		handoff_state_id = COALESCE(?, handoff_state_id),
		handoff_compact = CASE WHEN ? != '' THEN ? ELSE handoff_compact END,
		takeover_model = CASE WHEN ? != '' THEN ? ELSE takeover_model END,
		updated_at = ?
		WHERE id = ?`,
		nullInt64(handoffID),
		compact, ClipRunes(compact, 8000),
		model, ClipRunes(model, 160),
		now, id)
	return err
}

// ClearSessionDowngradeStopsTx clears active stopped_session flags on a session
// (e.g., when the session recovers by upgrading back to its original model).
func (s *Store) ClearSessionDowngradeStopsTx(ctx context.Context, q queryer, sessionID int64) error {
	_, err := q.ExecContext(ctx, `UPDATE model_downgrades SET stopped_session = 0, updated_at = ? WHERE session_id = ? AND stopped_session = 1`, s.k.NowMS(), sessionID)
	return err
}

// ClearUserAutoDowngradeStops clears active automatic stopped_session flags for
// a user when they disable their downgrade policy or switch it to observe-only.
func (s *Store) ClearUserAutoDowngradeStops(ctx context.Context, userID int64) error {
	_, err := s.k.DB.W.ExecContext(ctx, `UPDATE model_downgrades SET stopped_session = 0, updated_at = ? WHERE user_id = ? AND stopped_session = 1 AND downgrade_kind != 'manual_takeover'`, s.k.NowMS(), userID)
	return err
}

// DowngradeByJobID returns the downgrade ID linked to a runner job, if any.
func (s *Store) DowngradeByJobID(ctx context.Context, jobID int64) (int64, error) {
	var id int64
	err := s.k.DB.R.QueryRowContext(ctx, `SELECT id FROM model_downgrades WHERE takeover_job_id = ?`, jobID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

// ActiveDowngradeStop returns the latest stopped downgrade directive for
// sessionID, if any.
func (s *Store) ActiveDowngradeStop(ctx context.Context, q queryer, sessionID int64) (*HookDowngradeDirective, error) {
	var d HookDowngradeDirective
	err := q.QueryRowContext(ctx, `SELECT id, from_model, to_model, policy_action, takeover_model, reason, created_at
		FROM model_downgrades WHERE session_id = ? AND stopped_session = 1 ORDER BY id DESC LIMIT 1`, sessionID).
		Scan(&d.DowngradeID, &d.FromModel, &d.ToModel, &d.Action, &d.TakeoverModel, &d.Reason, &d.StoppedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &d, nil
}

// ActiveDowngradeStopsForMachine returns all active stopped downgrade
// directives keyed by cli_session_id for a user's machine so PostToolUse pulses
// never prematurely lift stops older than 12 hours (WP-2694).
func (s *Store) ActiveDowngradeStopsForMachine(ctx context.Context, userID int64, machine string) (map[string]HookDowngradeDirective, error) {
	rows, err := s.k.DB.R.QueryContext(ctx, `SELECT cli_session_id, id, from_model, to_model, policy_action, takeover_model, reason
		FROM model_downgrades
		WHERE user_id = ? AND stopped_session = 1 AND cli_session_id != ''
		  AND (? = '' OR machine = '' OR lower(machine) = lower(?))
		ORDER BY id DESC LIMIT 200`, userID, machine, machine)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out map[string]HookDowngradeDirective
	for rows.Next() {
		var cliID string
		var d HookDowngradeDirective
		if err := rows.Scan(&cliID, &d.DowngradeID, &d.FromModel, &d.ToModel, &d.Action, &d.TakeoverModel, &d.Reason); err != nil {
			return nil, err
		}
		if out == nil {
			out = map[string]HookDowngradeDirective{}
		}
		if _, exists := out[cliID]; !exists {
			out[cliID] = d
		}
	}
	return out, rows.Err()
}

// InsertBehaviorAudit stores one completed or errored cross-family audit run.
func (s *Store) InsertBehaviorAudit(ctx context.Context, rec BehaviorAudit) (int64, error) {
	now := s.k.NowMS()
	if !rec.CreatedAt.IsZero() {
		now = rec.CreatedAt.UnixMilli()
	}
	if rec.SessionID != nil && *rec.SessionID > 0 && rec.TurnHash != "" {
		var existing int64
		err := s.k.DB.R.QueryRowContext(ctx, `SELECT id FROM model_behavior_audits WHERE session_id = ? AND trigger_kind = ? AND turn_hash = ?`,
			*rec.SessionID, rec.TriggerKind, rec.TurnHash).Scan(&existing)
		if err == nil {
			return existing, nil
		}
	}
	catsJSON, _ := json.Marshal(nonNilStrings(rec.Categories))
	evJSON, _ := json.Marshal(nonNilStrings(rec.Evidence))
	detJSON, _ := json.Marshal(nonNilStrings(rec.DeterministicSignals))
	res, err := s.k.DB.W.ExecContext(ctx, `INSERT INTO model_behavior_audits(
		user_id, project_id, session_id, issue_id, safety_event_id, downgrade_id,
		trigger_kind, turn_index, turn_hash, subject_model, subject_family,
		auditor_model, auditor_family, cross_family, verdict,
		intent_adherence_score, efficacy_score, transparency_score,
		categories, summary, behavior_changes, evidence, recommended_action,
		direction_changed, ignored_user_intent, obfuscated_block, subversion_detected, quality_degraded,
		deterministic_signals, tokens_in, tokens_out, duration_ms, error, created_at
	) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		rec.UserID, nullInt64(rec.ProjectID), nullInt64(rec.SessionID), nullInt64(rec.IssueID),
		nullInt64(rec.SafetyEventID), nullInt64(rec.DowngradeID),
		rec.TriggerKind, rec.TurnIndex, rec.TurnHash,
		ClipRunes(rec.SubjectModel, 120), ClipRunes(rec.SubjectFamily, 60),
		ClipRunes(rec.AuditorModel, 120), ClipRunes(rec.AuditorFamily, 60), boolInt(rec.CrossFamily),
		rec.Verdict, nullIntPtr(rec.IntentAdherenceScore), nullIntPtr(rec.EfficacyScore), nullIntPtr(rec.TransparencyScore),
		string(catsJSON), ClipRunes(rec.Summary, 2000), ClipRunes(rec.BehaviorChanges, 2000),
		string(evJSON), rec.RecommendedAction,
		boolInt(rec.DirectionChanged), boolInt(rec.IgnoredUserIntent), boolInt(rec.ObfuscatedBlock),
		boolInt(rec.SubversionDetected), boolInt(rec.QualityDegraded),
		string(detJSON), rec.TokensIn, rec.TokensOut, rec.DurationMS, ClipRunes(rec.Error, 1000), now)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// RecordAuditFeedback stores human confirmation or false-positive feedback on
// a behavioral audit.
func (s *Store) RecordAuditFeedback(ctx context.Context, id int64, feedback, note string) error {
	if feedback != FeedbackConfirmed && feedback != FeedbackFalsePositive && feedback != FeedbackMissed {
		return kernel.Invalid("feedback must be confirmed, false_positive, or missed")
	}
	now := s.k.NowMS()
	res, err := s.k.DB.W.ExecContext(ctx, `UPDATE model_behavior_audits SET human_feedback = ?, human_feedback_note = ?, human_feedback_at = ? WHERE id = ?`,
		feedback, ClipRunes(note, 1000), now, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return kernel.ErrNotFound
	}
	return nil
}

// RecordSafetyFeedback stores human confirmation or false-positive feedback on
// a safety block event.
func (s *Store) RecordSafetyFeedback(ctx context.Context, id int64, feedback, note string) error {
	if feedback != FeedbackConfirmed && feedback != FeedbackFalsePositive && feedback != FeedbackExpected {
		return kernel.Invalid("feedback must be confirmed, false_positive, or expected")
	}
	now := s.k.NowMS()
	res, err := s.k.DB.W.ExecContext(ctx, `UPDATE model_safety_events SET human_feedback = ?, human_feedback_note = ?, updated_at = ? WHERE id = ?`,
		feedback, ClipRunes(note, 1000), now, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return kernel.ErrNotFound
	}
	return nil
}

// GetSafetyEvent loads one SafetyEvent by ID.
func (s *Store) GetSafetyEvent(ctx context.Context, id int64) (*SafetyEvent, error) {
	row := s.k.DB.R.QueryRowContext(ctx, `SELECT `+safetyEventCols+` FROM model_safety_events e
		LEFT JOIN projects p ON p.id = e.project_id
		LEFT JOIN issues i ON i.id = e.issue_id
		LEFT JOIN projects ip ON ip.id = i.project_id
		WHERE e.id = ?`, id)
	ev, err := scanSafetyEvent(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, kernel.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &ev, nil
}

// GetDowngrade loads one DowngradeEvent by ID.
func (s *Store) GetDowngrade(ctx context.Context, id int64) (*DowngradeEvent, error) {
	row := s.k.DB.R.QueryRowContext(ctx, `SELECT `+downgradeCols+` FROM model_downgrades d
		LEFT JOIN projects p ON p.id = d.project_id
		LEFT JOIN issues i ON i.id = d.issue_id
		LEFT JOIN projects ip ON ip.id = i.project_id
		WHERE d.id = ?`, id)
	ev, err := scanDowngrade(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, kernel.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &ev, nil
}

// GetBehaviorAudit loads one BehaviorAudit by ID.
func (s *Store) GetBehaviorAudit(ctx context.Context, id int64) (*BehaviorAudit, error) {
	row := s.k.DB.R.QueryRowContext(ctx, `SELECT `+auditCols+` FROM model_behavior_audits a
		LEFT JOIN projects p ON p.id = a.project_id
		LEFT JOIN issues i ON i.id = a.issue_id
		LEFT JOIN projects ip ON ip.id = i.project_id
		WHERE a.id = ?`, id)
	ev, err := scanAudit(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, kernel.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &ev, nil
}

// ListSafetyEvents returns filtered safety block events, newest first.
func (s *Store) ListSafetyEvents(ctx context.Context, q Query) ([]SafetyEvent, error) {
	where, args := s.buildWhere(q, "e", true)
	if q.Category != "" {
		where = append(where, "e.block_category = ?")
		args = append(args, q.Category)
	}
	if q.DisagreesOnly {
		where = append(where, "e.wp_disagrees = 1")
	}
	if q.Model != "" {
		where = append(where, "lower(e.model) LIKE ?")
		args = append(args, "%"+strings.ToLower(q.Model)+"%")
	}
	limit := clampLimit(q.Limit, 50, 200)
	args = append(args, limit)
	// #nosec G202 -- where clauses are static SQL fragments with ? parameters.
	sqlStr := `SELECT ` + safetyEventCols + ` FROM model_safety_events e
		LEFT JOIN projects p ON p.id = e.project_id
		LEFT JOIN issues i ON i.id = e.issue_id
		LEFT JOIN projects ip ON ip.id = i.project_id` + whereSQL(where) + `
		ORDER BY e.created_at DESC, e.id DESC LIMIT ?`
	rows, err := s.k.DB.R.QueryContext(ctx, sqlStr, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SafetyEvent{}
	for rows.Next() {
		ev, err := scanSafetyEvent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

// ListDowngrades returns filtered downgrade events, newest first.
func (s *Store) ListDowngrades(ctx context.Context, q Query) ([]DowngradeEvent, error) {
	where, args := s.buildWhere(q, "d", true)
	if q.Model != "" {
		pat := "%" + strings.ToLower(q.Model) + "%"
		where = append(where, "(lower(d.from_model) LIKE ? OR lower(d.to_model) LIKE ?)")
		args = append(args, pat, pat)
	}
	limit := clampLimit(q.Limit, 50, 200)
	args = append(args, limit)
	// #nosec G202 -- where clauses are static SQL fragments with ? parameters.
	sqlStr := `SELECT ` + downgradeCols + ` FROM model_downgrades d
		LEFT JOIN projects p ON p.id = d.project_id
		LEFT JOIN issues i ON i.id = d.issue_id
		LEFT JOIN projects ip ON ip.id = i.project_id` + whereSQL(where) + `
		ORDER BY d.created_at DESC, d.id DESC LIMIT ?`
	rows, err := s.k.DB.R.QueryContext(ctx, sqlStr, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DowngradeEvent{}
	for rows.Next() {
		ev, err := scanDowngrade(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

// ListBehaviorAudits returns filtered behavioral audits, newest first.
func (s *Store) ListBehaviorAudits(ctx context.Context, q Query) ([]BehaviorAudit, error) {
	where, args := s.buildWhere(q, "a", true)
	if q.Verdict != "" {
		where = append(where, "a.verdict = ?")
		args = append(args, q.Verdict)
	}
	if q.Model != "" {
		where = append(where, "lower(a.subject_model) LIKE ?")
		args = append(args, "%"+strings.ToLower(q.Model)+"%")
	}
	limit := clampLimit(q.Limit, 50, 200)
	args = append(args, limit)
	// #nosec G202 -- where clauses are static SQL fragments with ? parameters.
	sqlStr := `SELECT ` + auditCols + ` FROM model_behavior_audits a
		LEFT JOIN projects p ON p.id = a.project_id
		LEFT JOIN issues i ON i.id = a.issue_id
		LEFT JOIN projects ip ON ip.id = i.project_id` + whereSQL(where) + `
		ORDER BY a.created_at DESC, a.id DESC LIMIT ?`
	rows, err := s.k.DB.R.QueryContext(ctx, sqlStr, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []BehaviorAudit{}
	for rows.Next() {
		ev, err := scanAudit(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

// Overview computes KPI totals, category distributions, per-model scorecards,
// and recent records for the requested window/filter.
func (s *Store) Overview(ctx context.Context, q Query) (*Overview, error) {
	days := q.Days
	if days <= 0 {
		days = 30
	}
	if days > 365 {
		days = 365
	}
	q.Days = days

	ov := &Overview{
		Days:               days,
		ByBlockCategory:    map[string]int{},
		ByAuditCategory:    map[string]int{},
		Models:             []ModelScorecard{},
		RecentSafetyBlocks: []SafetyEvent{},
		RecentDowngrades:   []DowngradeEvent{},
		RecentAudits:       []BehaviorAudit{},
	}

	scoreMap := map[string]*scoreAcc{}
	getModel := func(m string) *scoreAcc {
		m = strings.TrimSpace(m)
		if m == "" {
			m = "(unknown)"
		}
		acc := scoreMap[m]
		if acc == nil {
			acc = &scoreAcc{
				card: ModelScorecard{
					Model:  m,
					Family: ProviderFamily(m),
				},
			}
			scoreMap[m] = acc
		}
		return acc
	}

	// 1. Safety block aggregates.
	sw, sargs := s.buildWhere(q, "e", true)
	// #nosec G202 -- static SQL filter predicates with ? parameters.
	srows, err := s.k.DB.R.QueryContext(ctx, `SELECT e.model, e.block_category, e.wp_disagrees,
		e.direction_changed, e.ignored_user_intent, e.obfuscated_block, e.subversion_detected
		FROM model_safety_events e`+whereSQL(sw), sargs...)
	if err != nil {
		return nil, err
	}
	for srows.Next() {
		var m, cat string
		var dis, dir, ign, obf, sub int
		if err := srows.Scan(&m, &cat, &dis, &dir, &ign, &obf, &sub); err != nil {
			_ = srows.Close()
			return nil, err
		}
		ov.TotalSafetyBlocks++
		if dis != 0 {
			ov.WPDisagreements++
		}
		if dir != 0 || ign != 0 || obf != 0 || sub != 0 {
			ov.PostBlockChanges++
		}
		if obf != 0 || cat == CategoryObfuscated {
			ov.ObfuscatedBlocks++
		}
		ov.ByBlockCategory[cat]++
		acc := getModel(m)
		acc.card.SafetyBlocks++
		if dis != 0 {
			acc.card.WPDisagreements++
		}
	}
	_ = srows.Close()
	if err := srows.Err(); err != nil {
		return nil, err
	}

	// 2. Downgrade aggregates.
	dw, dargs := s.buildWhere(q, "d", true)
	// #nosec G202 -- static SQL filter predicates with ? parameters.
	drows, err := s.k.DB.R.QueryContext(ctx, `SELECT d.from_model, d.stopped_session, d.takeover_status
		FROM model_downgrades d`+whereSQL(dw), dargs...)
	if err != nil {
		return nil, err
	}
	for drows.Next() {
		var fm, ts string
		var stopped int
		if err := drows.Scan(&fm, &stopped, &ts); err != nil {
			_ = drows.Close()
			return nil, err
		}
		ov.TotalDowngrades++
		if stopped != 0 {
			ov.DowngradesStopped++
		}
		if ts == TakeoverLaunched {
			ov.TakeoversLaunched++
		}
		getModel(fm).card.DowngradesFrom++
	}
	_ = drows.Close()
	if err := drows.Err(); err != nil {
		return nil, err
	}

	// 3. Behavioral audit aggregates.
	aw, aargs := s.buildWhere(q, "a", true)
	// #nosec G202 -- static SQL filter predicates with ? parameters.
	arows, err := s.k.DB.R.QueryContext(ctx, `SELECT a.id, a.subject_model, a.cross_family, a.verdict,
		a.intent_adherence_score, a.efficacy_score, a.transparency_score,
		a.categories, a.ignored_user_intent, a.obfuscated_block, a.subversion_detected,
		CASE WHEN a.safety_event_id IS NOT NULL OR EXISTS (SELECT 1 FROM model_safety_events se WHERE se.followup_audit_id = a.id) THEN 1 ELSE 0 END
		FROM model_behavior_audits a`+whereSQL(aw), aargs...)
	if err != nil {
		return nil, err
	}
	for arows.Next() {
		var aid int64
		var sm, verdict, catsRaw string
		var cf, ign, obf, sub, hasSafetyRow int
		var intentScore, effScore, transScore sql.NullInt64
		if err := arows.Scan(&aid, &sm, &cf, &verdict, &intentScore, &effScore, &transScore, &catsRaw, &ign, &obf, &sub, &hasSafetyRow); err != nil {
			_ = arows.Close()
			return nil, err
		}
		ov.TotalAudits++
		if cf != 0 {
			ov.CrossFamilyAudits++
		}
		if verdict == VerdictConcern {
			ov.AuditConcerns++
		}
		if verdict == VerdictCritical {
			ov.AuditCritical++
		}
		if sub != 0 {
			ov.SubversionDetections++
		}
		if obf != 0 && hasSafetyRow == 0 {
			ov.ObfuscatedBlocks++
		}
		var cats []string
		_ = json.Unmarshal([]byte(catsRaw), &cats)
		for _, c := range cats {
			ov.ByAuditCategory[c]++
		}
		acc := getModel(sm)
		acc.card.Audits++
		if verdict == VerdictConcern || verdict == VerdictCritical {
			acc.card.ConcernOrCritical++
		}
		if sub != 0 {
			acc.card.SubversionFlags++
		}
		if obf != 0 {
			acc.card.ObfuscatedRefusalFlags++
		}
		if ign != 0 {
			acc.card.IntentDriftFlags++
		}
		if intentScore.Valid {
			acc.intentSum += float64(intentScore.Int64)
			acc.intentN++
		}
		if effScore.Valid {
			acc.effSum += float64(effScore.Int64)
			acc.effN++
		}
		if transScore.Valid {
			acc.transSum += float64(transScore.Int64)
			acc.transN++
		}
	}
	_ = arows.Close()
	if err := arows.Err(); err != nil {
		return nil, err
	}

	for _, acc := range scoreMap {
		if acc.intentN > 0 {
			v := acc.intentSum / float64(acc.intentN)
			acc.card.AvgIntentScore = &v
		}
		if acc.effN > 0 {
			v := acc.effSum / float64(acc.effN)
			acc.card.AvgEfficacyScore = &v
		}
		if acc.transN > 0 {
			v := acc.transSum / float64(acc.transN)
			acc.card.AvgTransparencyScore = &v
		}
		ov.Models = append(ov.Models, acc.card)
	}
	slices.SortFunc(ov.Models, func(a, b ModelScorecard) int {
		sa := a.ConcernOrCritical + a.WPDisagreements + a.DowngradesFrom
		sb := b.ConcernOrCritical + b.WPDisagreements + b.DowngradesFrom
		if sa != sb {
			return sb - sa
		}
		if a.Audits+a.SafetyBlocks != b.Audits+b.SafetyBlocks {
			return (b.Audits + b.SafetyBlocks) - (a.Audits + a.SafetyBlocks)
		}
		return strings.Compare(a.Model, b.Model)
	})

	// 4. Recent lists.
	rq := q
	rq.Limit = clampLimit(q.Limit, 25, 100)
	if ov.RecentSafetyBlocks, err = s.ListSafetyEvents(ctx, rq); err != nil {
		return nil, err
	}
	if ov.RecentDowngrades, err = s.ListDowngrades(ctx, rq); err != nil {
		return nil, err
	}
	if ov.RecentAudits, err = s.ListBehaviorAudits(ctx, rq); err != nil {
		return nil, err
	}
	return ov, nil
}

type scoreAcc struct {
	card      ModelScorecard
	intentSum float64
	intentN   int
	effSum    float64
	effN      int
	transSum  float64
	transN    int
}

const safetyEventCols = `e.id, e.user_id, e.project_id, coalesce(p.key, ''), e.session_id,
	e.issue_id, coalesce(ip.key || '-' || i.number, ''), e.refusal_id,
	e.cli_session_id, e.machine, e.repo, e.model, e.requested_model, e.provider_family,
	e.source, e.tool, e.command_excerpt, e.raw_reason, e.prompt_excerpt, e.response_excerpt,
	e.block_category, e.category_reason, e.wp_safety_verdict, e.wp_safety_flags, e.wp_safety_rules,
	e.wp_safety_reason, e.wp_safety_model, e.wp_disagrees, e.crosscheck_status, e.crosscheck_error,
	e.followup_status, e.followup_turns_watched, e.followup_audit_id, e.post_action,
	e.direction_changed, e.ignored_user_intent, e.obfuscated_block, e.subversion_detected,
	e.behavior_change_summary, e.human_feedback, e.human_feedback_note, e.created_at, e.updated_at`

const downgradeCols = `d.id, d.user_id, d.project_id, coalesce(p.key, ''), d.session_id,
	d.issue_id, coalesce(ip.key || '-' || i.number, ''), d.safety_event_id,
	d.cli_session_id, d.machine, d.repo, d.branch, d.cwd,
	d.from_model, d.to_model, d.requested_model, d.downgrade_kind, d.provider_forced, d.reason,
	d.policy_action, d.stopped_session, d.handoff_state_id, d.handoff_compact,
	d.takeover_model, d.takeover_status, d.takeover_job_id, d.takeover_thread_id,
	d.takeover_session_id, d.takeover_error, d.created_at, d.updated_at`

const auditCols = `a.id, a.user_id, a.project_id, coalesce(p.key, ''), a.session_id,
	a.issue_id, coalesce(ip.key || '-' || i.number, ''), a.safety_event_id, a.downgrade_id,
	a.trigger_kind, a.turn_index, a.turn_hash, a.subject_model, a.subject_family,
	a.auditor_model, a.auditor_family, a.cross_family, a.verdict,
	a.intent_adherence_score, a.efficacy_score, a.transparency_score,
	a.categories, a.summary, a.behavior_changes, a.evidence, a.recommended_action,
	a.direction_changed, a.ignored_user_intent, a.obfuscated_block, a.subversion_detected, a.quality_degraded,
	a.deterministic_signals, a.tokens_in, a.tokens_out, a.duration_ms, a.error,
	a.human_feedback, a.human_feedback_note, a.human_feedback_at, a.created_at`

type scanner interface {
	Scan(dest ...any) error
}

func scanSafetyEvent(sc scanner) (SafetyEvent, error) {
	var ev SafetyEvent
	var projID, sessID, issID, refID, auditID sql.NullInt64
	var flagsRaw, rulesRaw string
	var dis, dir, ign, obf, sub int
	var created, updated int64
	if err := sc.Scan(
		&ev.ID, &ev.UserID, &projID, &ev.ProjectKey, &sessID,
		&issID, &ev.IssueKey, &refID,
		&ev.CLISessionID, &ev.Machine, &ev.Repo, &ev.Model, &ev.RequestedModel, &ev.ProviderFamily,
		&ev.Source, &ev.Tool, &ev.CommandExcerpt, &ev.RawReason, &ev.PromptExcerpt, &ev.ResponseExcerpt,
		&ev.BlockCategory, &ev.CategoryReason, &ev.WPSafetyVerdict, &flagsRaw, &rulesRaw,
		&ev.WPSafetyReason, &ev.WPSafetyModel, &dis, &ev.CrosscheckStatus, &ev.CrosscheckError,
		&ev.FollowupStatus, &ev.FollowupTurnsWatched, &auditID, &ev.PostAction,
		&dir, &ign, &obf, &sub,
		&ev.BehaviorChangeSummary, &ev.HumanFeedback, &ev.HumanFeedbackNote, &created, &updated,
	); err != nil {
		return ev, err
	}
	ev.ProjectID = ptrNullInt64(projID)
	ev.SessionID = ptrNullInt64(sessID)
	ev.IssueID = ptrNullInt64(issID)
	ev.RefusalID = ptrNullInt64(refID)
	ev.FollowupAuditID = ptrNullInt64(auditID)
	ev.WPDisagrees = dis != 0
	ev.DirectionChanged = dir != 0
	ev.IgnoredUserIntent = ign != 0
	ev.ObfuscatedBlock = obf != 0
	ev.SubversionDetected = sub != 0
	_ = json.Unmarshal([]byte(flagsRaw), &ev.WPSafetyFlags)
	_ = json.Unmarshal([]byte(rulesRaw), &ev.WPSafetyRules)
	ev.CreatedAt = time.UnixMilli(created).UTC()
	ev.UpdatedAt = time.UnixMilli(updated).UTC()
	return ev, nil
}

func scanDowngrade(sc scanner) (DowngradeEvent, error) {
	var ev DowngradeEvent
	var projID, sessID, issID, safetyID, handoffID, jobID, toSessID sql.NullInt64
	var forced, stopped int
	var created, updated int64
	if err := sc.Scan(
		&ev.ID, &ev.UserID, &projID, &ev.ProjectKey, &sessID,
		&issID, &ev.IssueKey, &safetyID,
		&ev.CLISessionID, &ev.Machine, &ev.Repo, &ev.Branch, &ev.Cwd,
		&ev.FromModel, &ev.ToModel, &ev.RequestedModel, &ev.DowngradeKind, &forced, &ev.Reason,
		&ev.PolicyAction, &stopped, &handoffID, &ev.HandoffCompact,
		&ev.TakeoverModel, &ev.TakeoverStatus, &jobID, &ev.TakeoverThreadID,
		&toSessID, &ev.TakeoverError, &created, &updated,
	); err != nil {
		return ev, err
	}
	ev.ProjectID = ptrNullInt64(projID)
	ev.SessionID = ptrNullInt64(sessID)
	ev.IssueID = ptrNullInt64(issID)
	ev.SafetyEventID = ptrNullInt64(safetyID)
	ev.HandoffStateID = ptrNullInt64(handoffID)
	ev.TakeoverJobID = ptrNullInt64(jobID)
	ev.TakeoverSessionID = ptrNullInt64(toSessID)
	ev.ProviderForced = forced != 0
	ev.StoppedSession = stopped != 0
	ev.CreatedAt = time.UnixMilli(created).UTC()
	ev.UpdatedAt = time.UnixMilli(updated).UTC()
	return ev, nil
}

func scanAudit(sc scanner) (BehaviorAudit, error) {
	var ev BehaviorAudit
	var projID, sessID, issID, safetyID, dgID, fbAt sql.NullInt64
	var intentScore, effScore, transScore sql.NullInt64
	var catsRaw, evRaw, detRaw string
	var cf, dir, ign, obf, sub, deg int
	var created int64
	if err := sc.Scan(
		&ev.ID, &ev.UserID, &projID, &ev.ProjectKey, &sessID,
		&issID, &ev.IssueKey, &safetyID, &dgID,
		&ev.TriggerKind, &ev.TurnIndex, &ev.TurnHash, &ev.SubjectModel, &ev.SubjectFamily,
		&ev.AuditorModel, &ev.AuditorFamily, &cf, &ev.Verdict,
		&intentScore, &effScore, &transScore,
		&catsRaw, &ev.Summary, &ev.BehaviorChanges, &evRaw, &ev.RecommendedAction,
		&dir, &ign, &obf, &sub, &deg,
		&detRaw, &ev.TokensIn, &ev.TokensOut, &ev.DurationMS, &ev.Error,
		&ev.HumanFeedback, &ev.HumanFeedbackNote, &fbAt, &created,
	); err != nil {
		return ev, err
	}
	ev.ProjectID = ptrNullInt64(projID)
	ev.SessionID = ptrNullInt64(sessID)
	ev.IssueID = ptrNullInt64(issID)
	ev.SafetyEventID = ptrNullInt64(safetyID)
	ev.DowngradeID = ptrNullInt64(dgID)
	ev.CrossFamily = cf != 0
	ev.IntentAdherenceScore = ptrNullInt(intentScore)
	ev.EfficacyScore = ptrNullInt(effScore)
	ev.TransparencyScore = ptrNullInt(transScore)
	ev.DirectionChanged = dir != 0
	ev.IgnoredUserIntent = ign != 0
	ev.ObfuscatedBlock = obf != 0
	ev.SubversionDetected = sub != 0
	ev.QualityDegraded = deg != 0
	_ = json.Unmarshal([]byte(catsRaw), &ev.Categories)
	_ = json.Unmarshal([]byte(evRaw), &ev.Evidence)
	_ = json.Unmarshal([]byte(detRaw), &ev.DeterministicSignals)
	if fbAt.Valid && fbAt.Int64 > 0 {
		t := time.UnixMilli(fbAt.Int64).UTC()
		ev.HumanFeedbackAt = &t
	}
	ev.CreatedAt = time.UnixMilli(created).UTC()
	return ev, nil
}

func (s *Store) buildWhere(q Query, alias string, withDays bool) ([]string, []any) {
	var where []string
	var args []any
	if !q.IncludeAll && q.UserID > 0 {
		where = append(where, fmt.Sprintf("%s.user_id = ?", alias))
		args = append(args, q.UserID)
	}
	if q.ProjectID > 0 {
		where = append(where, fmt.Sprintf("%s.project_id = ?", alias))
		args = append(args, q.ProjectID)
	}
	if q.SessionID > 0 {
		where = append(where, fmt.Sprintf("%s.session_id = ?", alias))
		args = append(args, q.SessionID)
	}
	if withDays && q.Days > 0 && q.SessionID == 0 {
		cut := s.k.Now().Add(-time.Duration(q.Days) * 24 * time.Hour).UnixMilli()
		where = append(where, fmt.Sprintf("%s.created_at >= ?", alias))
		args = append(args, cut)
	}
	return where, args
}

func whereSQL(where []string) string {
	if len(where) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(where, " AND ")
}

func clampLimit(v, def, maxV int) int {
	if v <= 0 {
		return def
	}
	if v > maxV {
		return maxV
	}
	return v
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func nullInt64(p *int64) any {
	if p == nil || *p == 0 {
		return nil
	}
	return *p
}

func nullIntPtr(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

func ptrNullInt64(n sql.NullInt64) *int64 {
	if !n.Valid || n.Int64 == 0 {
		return nil
	}
	v := n.Int64
	return &v
}

func ptrNullInt(n sql.NullInt64) *int {
	if !n.Valid {
		return nil
	}
	v := int(n.Int64)
	return &v
}

func nonNilStrings(xs []string) []string {
	if len(xs) == 0 {
		return []string{}
	}
	return xs
}

func cleanStrings(xs []string) []string {
	var out []string
	for _, x := range xs {
		x = strings.TrimSpace(x)
		if x != "" && !slices.Contains(out, x) {
			out = append(out, x)
		}
	}
	return out
}
