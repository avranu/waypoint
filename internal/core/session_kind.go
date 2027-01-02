package core

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/transcript/wire"
)

// Canonical SessionKind values shared across session fact derivation,
// cross-session fact queries (WP-2386 Req 3), and corpus projection (WP-ADR181).
const (
	SessionKindHuman      = "human"
	SessionKindAutopilot  = "autopilot"
	SessionKindReview     = "review"
	SessionKindSubagent   = "subagent"
	SessionKindRunner     = "runner"
	SessionKindAutomation = "automation"
	SessionKindUnknown    = "unknown"
)

// ValidSessionKinds lists all canonical SessionKind values.
var ValidSessionKinds = []string{
	SessionKindHuman,
	SessionKindAutopilot,
	SessionKindReview,
	SessionKindSubagent,
	SessionKindRunner,
	SessionKindAutomation,
	SessionKindUnknown,
}

// IsValidSessionKind reports whether k is one of the canonical SessionKind values.
func IsValidSessionKind(k string) bool {
	switch k {
	case SessionKindHuman, SessionKindAutopilot, SessionKindReview, SessionKindSubagent, SessionKindRunner, SessionKindAutomation, SessionKindUnknown:
		return true
	}
	return false
}

// SessionKindSignals holds all structural provenance signals for one session
// file so ClassifySessionKindFromSignals stays pure and reusable across
// server packages and tests.
type SessionKindSignals struct {
	File              string   // archived file key (e.g. "main", "subagents/agent-1.jsonl")
	PieceKind         string   // transcript_pieces.kind (e.g. "antigravity_subagent", "opencode_subagent")
	WireIsSubagent    bool     // from wire.SessionMetaBlock.IsSubagent (Codex session_meta, OpenCode parent_id)
	RunnerJobKind     string   // runner_jobs.kind when spawned by or linked to a runner job
	RunnerJobSource   string   // runner_jobs.source
	SpawnedBy         string   // agent_sessions.spawned_by
	AgentSessionKind  string   // agent_sessions.kind ("yours" or "task")
	PromptTypedKinds  []string // chronological session_events.typed_kind values for kind='prompt'
	HasHumanPromptRow bool     // verified row exists in session_human_prompts
}

// ClassifySessionKindFromSignals determines the canonical SessionKind from
// structural provenance signals alone (no fragile prompt-text heuristics).
func ClassifySessionKindFromSignals(sig SessionKindSignals) string {
	// 1. Structural subagents are ALWAYS subagent (never human).
	if wire.IsSubagentFile(sig.File, sig.PieceKind) || sig.WireIsSubagent {
		return SessionKindSubagent
	}

	// 2. Runner job provenance (spawned_by_job or linked runner_jobs row).
	if sig.RunnerJobKind != "" || sig.RunnerJobSource != "" {
		return classifyRunnerJobKind(sig.RunnerJobKind, sig.RunnerJobSource)
	}

	// 3. agent_sessions.spawned_by structural launcher provenance.
	if sp := strings.ToLower(strings.TrimSpace(sig.SpawnedBy)); sp != "" {
		switch {
		case strings.HasPrefix(sp, "scout:"), strings.HasPrefix(sp, "subagent:"):
			return SessionKindSubagent
		case strings.Contains(sp, "review"), strings.Contains(sp, "audit"):
			return SessionKindReview
		case strings.Contains(sp, "autopilot"):
			return SessionKindAutopilot
		case strings.Contains(sp, "automation"), strings.Contains(sp, "bot"), strings.Contains(sp, "cron"), strings.Contains(sp, "warm"):
			return SessionKindAutomation
		default:
			return SessionKindRunner
		}
	}

	// 4. Durable session_events.typed_kind provenance (chronological prompts).
	if len(sig.PromptTypedKinds) > 0 {
		first := strings.TrimSpace(sig.PromptTypedKinds[0])
		switch {
		case first == kernel.TypedReview:
			return SessionKindReview
		case first == kernel.TypedKickoff:
			return SessionKindAutopilot
		case first == "", kernel.TypedCarriesPerson(first):
			return SessionKindHuman
		}
		// First prompt was a Waypoint-only control prompt (compact/keep_warm/exit);
		// scan subsequent prompts for what actually drove the session.
		for _, tk := range sig.PromptTypedKinds[1:] {
			tk = strings.TrimSpace(tk)
			switch {
			case tk == kernel.TypedReview:
				return SessionKindReview
			case tk == kernel.TypedKickoff:
				return SessionKindAutopilot
			case tk == "", kernel.TypedCarriesPerson(tk):
				return SessionKindHuman
			}
		}
		return SessionKindAutomation
	}

	// 5. Verified human prompt record.
	if sig.HasHumanPromptRow {
		return SessionKindHuman
	}

	// 6. agent_sessions.kind fallback.
	switch strings.TrimSpace(sig.AgentSessionKind) {
	case SessionYours:
		return SessionKindHuman
	case SessionTask:
		return SessionKindAutopilot
	}

	return SessionKindUnknown
}

func classifyRunnerJobKind(jobKind, source string) string {
	src := strings.ToLower(strings.TrimSpace(source))
	switch {
	case jobKind == JobReview, jobKind == JobAudit,
		src == "audit", src == autopilotReviewSource, src == "periodic_review", src == "periodic_review_verify":
		return SessionKindReview
	case jobKind == JobAutopilot, jobKind == JobAutopilotStart, src == "autopilot":
		return SessionKindAutopilot
	case src == "automation_step", src == "bot_run", src == cacheWarmSource:
		return SessionKindAutomation
	default:
		return SessionKindRunner
	}
}

// ClassifySessionKind looks up all structural provenance in waypoint.db for an
// archived session file and returns its canonical SessionKind.
func (s *Service) ClassifySessionKind(ctx context.Context, q queryer, userID int64, machine, rawSession, canonicalSession, file, pieceKind string, wireIsSubagent bool) (string, error) {
	sig := SessionKindSignals{
		File:           file,
		PieceKind:      pieceKind,
		WireIsSubagent: wireIsSubagent,
	}
	if wire.IsSubagentFile(file, pieceKind) || wireIsSubagent {
		return SessionKindSubagent, nil
	}

	// Resolve candidate cli_id values (raw session key and canonical native ID).
	candidates := []string{rawSession}
	if canonicalSession != "" && canonicalSession != rawSession {
		candidates = append(candidates, canonicalSession)
	}

	// Look up agent_sessions for this user + cli_id (preferring matching machine).
	var sessID int64
	var spawnedByJob, runnerJob sql.NullInt64
	var spawnedBy, sessKind string
	foundSession := false
	for _, cid := range candidates {
		if cid == "" {
			continue
		}
		err := q.QueryRowContext(ctx, `SELECT id, spawned_by_job, runner_job, coalesce(spawned_by, ''), coalesce(kind, '')
			FROM agent_sessions
			WHERE user_id = ? AND cli_id = ?
			ORDER BY (machine = ?) DESC, id DESC LIMIT 1`,
			userID, cid, machine).Scan(&sessID, &spawnedByJob, &runnerJob, &spawnedBy, &sessKind)
		if err == nil {
			foundSession = true
			break
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return SessionKindUnknown, err
		}
	}

	if foundSession {
		sig.SpawnedBy = spawnedBy
		sig.AgentSessionKind = sessKind
		jobID := int64(0)
		if spawnedByJob.Valid && spawnedByJob.Int64 > 0 {
			jobID = spawnedByJob.Int64
		} else if runnerJob.Valid && runnerJob.Int64 > 0 {
			jobID = runnerJob.Int64
		}
		if jobID > 0 {
			var jk, jsrc string
			if err := q.QueryRowContext(ctx, `SELECT coalesce(kind, ''), coalesce(source, '') FROM runner_jobs WHERE id = ?`, jobID).Scan(&jk, &jsrc); err == nil {
				sig.RunnerJobKind = jk
				sig.RunnerJobSource = jsrc
			}
		}
		rows, err := q.QueryContext(ctx, `SELECT coalesce(typed_kind, '') FROM session_events WHERE session_id = ? AND kind = 'prompt' ORDER BY id ASC LIMIT 20`, sessID)
		if err != nil {
			return SessionKindUnknown, err
		}
		for rows.Next() {
			var tk string
			if err := rows.Scan(&tk); err != nil {
				_ = rows.Close()
				return SessionKindUnknown, err
			}
			sig.PromptTypedKinds = append(sig.PromptTypedKinds, tk)
		}
		if err := closeRows(rows); err != nil {
			return SessionKindUnknown, err
		}
		var hasHP int
		if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM session_human_prompts WHERE user_id = ? AND session_id = ?)`, userID, sessID).Scan(&hasHP); err == nil && hasHP == 1 {
			sig.HasHumanPromptRow = true
		}
	} else {
		// No agent_sessions row (e.g. a runner job that ran without hooks or a
		// non-Claude runner job): check bounded recent runner_jobs for this owner
		// whose result JSON records this session_id or session_ids.
		for _, cid := range candidates {
			if cid == "" {
				continue
			}
			var jk, jsrc string
			err := q.QueryRowContext(ctx, `SELECT coalesce(kind, ''), coalesce(source, '')
				FROM (SELECT id, kind, source, result FROM runner_jobs WHERE owner_id = ? AND result IS NOT NULL AND json_valid(result) ORDER BY id DESC LIMIT 500)
				WHERE json_extract(result, '$.session_id') = ?
				   OR EXISTS (SELECT 1 FROM json_each(CASE WHEN json_type(result, '$.session_ids') = 'array' THEN json_extract(result, '$.session_ids') ELSE '[]' END) WHERE value = ?)
				LIMIT 1`, userID, cid, cid).Scan(&jk, &jsrc)
			if err == nil {
				sig.RunnerJobKind = jk
				sig.RunnerJobSource = jsrc
				break
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return SessionKindUnknown, err
			}
		}
	}

	return ClassifySessionKindFromSignals(sig), nil
}

// resolveSessionRepo finds the repository name (owner/repo) for a session from
// usage_sessions, agent_sessions, or transcript metadata.
func (s *Service) resolveSessionRepo(ctx context.Context, q queryer, userID int64, machine, rawSession, canonicalSession, metaRepo string) string {
	if r := strings.TrimSpace(metaRepo); r != "" {
		return r
	}
	candidates := []string{rawSession}
	if canonicalSession != "" && canonicalSession != rawSession {
		candidates = append(candidates, canonicalSession)
	}
	for _, cid := range candidates {
		if cid == "" {
			continue
		}
		var repo string
		if err := q.QueryRowContext(ctx, `SELECT coalesce(repo, '') FROM agent_sessions WHERE user_id = ? AND cli_id = ? AND coalesce(repo, '') != '' ORDER BY (machine = ?) DESC, id DESC LIMIT 1`,
			userID, cid, machine).Scan(&repo); err == nil && strings.TrimSpace(repo) != "" {
			return strings.TrimSpace(repo)
		}
	}
	for _, cid := range candidates {
		if cid == "" {
			continue
		}
		var repo string
		if err := q.QueryRowContext(ctx, `SELECT coalesce(repo, '') FROM usage_sessions WHERE user_id = ? AND session = ? AND coalesce(repo, '') != '' ORDER BY (machine = ?) DESC, last_seen_at DESC LIMIT 1`,
			userID, cid, machine).Scan(&repo); err == nil && strings.TrimSpace(repo) != "" {
			return strings.TrimSpace(repo)
		}
	}
	return ""
}
