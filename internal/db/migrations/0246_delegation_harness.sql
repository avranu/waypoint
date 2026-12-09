-- Record which CLI harness received each delegation trial assignment so
-- per-harness guidance changes don't pollute Claude's A/B baseline and trial
-- history shows which variant was served (WP-2260).
ALTER TABLE delegation_assignments ADD COLUMN harness TEXT NOT NULL DEFAULT '';

-- Index agent_sessions(issue_id) so the backfill's per-issue session lookups
-- (and future session lookups by issue) avoid full-table scans.
CREATE INDEX IF NOT EXISTS agent_sessions_issue ON agent_sessions(issue_id) WHERE issue_id IS NOT NULL;

-- Backfill pre-existing rows from durable draw-time evidence so prior
-- non-Claude draws don't pollute Claude's partition even after shipping or
-- releasing clears issues.claimed_by. The ±60000 ms (60 s) slack around
-- assigned_at accommodates clock skew and the brief gap between claimIssueTx /
-- session heartbeat writes and IssueArms drawing the delegation arm:
--   1. agent_runs covering assigned_at (joining agent_sessions for session-backed
--      runs, falling back to agent_runs.agent for session-less runs),
--   2. agent_sessions covering assigned_at when no run row covers draw time,
--   3. issues.claimed_by when still set, else 'claude'.
UPDATE delegation_assignments
SET harness = coalesce(
    (
        SELECT CASE
            WHEN trim(coalesce(s.cli, '')) != '' THEN
                CASE
                    WHEN lower(trim(s.cli)) IN ('claude', 'claude-code') THEN 'claude'
                    WHEN lower(trim(s.cli)) IN ('antigravity', 'agy', 't3', 't3code') THEN 'antigravity'
                    WHEN lower(trim(s.cli)) IN ('gemini-cli', 'gemini') THEN 'gemini-cli'
                    WHEN lower(trim(s.cli)) IN ('codex', 'openai-codex') THEN 'codex'
                    ELSE lower(trim(s.cli))
                END
            WHEN trim(coalesce(r.agent, '')) != '' THEN
                CASE
                    WHEN lower(trim(r.agent)) = 'agy'
                        OR lower(r.agent) LIKE '%antigravity%'
                        OR lower(r.agent) LIKE '%t3code%'
                        OR lower(r.agent) LIKE '%t3-code%' THEN 'antigravity'
                    WHEN lower(r.agent) LIKE '%gemini-cli%' THEN 'gemini-cli'
                    WHEN lower(r.agent) LIKE '%gemini%' THEN 'antigravity'
                    WHEN lower(r.agent) LIKE '%codex%' THEN 'codex'
                    WHEN lower(r.agent) LIKE '%opencode%' THEN 'opencode'
                    WHEN lower(r.agent) LIKE '%cursor%' THEN 'cursor'
                    WHEN lower(r.agent) LIKE '%claude%'
                        OR lower(r.agent) LIKE '%anthropic%' THEN 'claude'
                    ELSE 'other'
                END
            ELSE NULL
        END
        FROM agent_runs r
        LEFT JOIN agent_sessions s ON s.id = r.session_id
        WHERE r.issue_id = delegation_assignments.issue_id
          AND r.started_at <= delegation_assignments.assigned_at + 60000
          AND coalesce(r.ended_at, 9223372036854775807) >= delegation_assignments.assigned_at - 60000
          AND (trim(coalesce(s.cli, '')) != '' OR trim(coalesce(r.agent, '')) != '')
        ORDER BY abs(r.started_at - delegation_assignments.assigned_at) ASC, r.id DESC
        LIMIT 1
    ),
    (
        SELECT CASE
            WHEN lower(trim(s.cli)) IN ('claude', 'claude-code') THEN 'claude'
            WHEN lower(trim(s.cli)) IN ('antigravity', 'agy', 't3', 't3code') THEN 'antigravity'
            WHEN lower(trim(s.cli)) IN ('gemini-cli', 'gemini') THEN 'gemini-cli'
            WHEN lower(trim(s.cli)) IN ('codex', 'openai-codex') THEN 'codex'
            ELSE lower(trim(s.cli))
        END
        FROM agent_sessions s
        WHERE s.issue_id = delegation_assignments.issue_id
          AND trim(coalesce(s.cli, '')) != ''
          AND s.started_at <= delegation_assignments.assigned_at + 60000
          AND s.last_seen_at >= delegation_assignments.assigned_at - 60000
        ORDER BY abs(s.started_at - delegation_assignments.assigned_at) ASC, s.id DESC
        LIMIT 1
    ),
    (
        SELECT CASE
            WHEN trim(coalesce(i.claimed_by, '')) = '' THEN 'claude'
            WHEN lower(trim(i.claimed_by)) = 'agy'
                OR lower(i.claimed_by) LIKE '%antigravity%'
                OR lower(i.claimed_by) LIKE '%t3code%'
                OR lower(i.claimed_by) LIKE '%t3-code%' THEN 'antigravity'
            WHEN lower(i.claimed_by) LIKE '%gemini-cli%' THEN 'gemini-cli'
            WHEN lower(i.claimed_by) LIKE '%gemini%' THEN 'antigravity'
            WHEN lower(i.claimed_by) LIKE '%codex%' THEN 'codex'
            WHEN lower(i.claimed_by) LIKE '%opencode%' THEN 'opencode'
            WHEN lower(i.claimed_by) LIKE '%cursor%' THEN 'cursor'
            WHEN lower(i.claimed_by) LIKE '%claude%'
                OR lower(i.claimed_by) LIKE '%anthropic%' THEN 'claude'
            ELSE 'other'
        END
        FROM issues i
        WHERE i.id = delegation_assignments.issue_id
    ),
    'claude'
)
WHERE harness = '';

-- Mark pre-existing thompson rows 'mixed' whenever any overlapping or later
-- agent_runs row, overlapping agent_sessions row, or non-empty issues.claimed_by
-- on the same issue points to a different harness than the backfilled harness
-- (excluding a generic Gemini model name claimed inside a gemini-cli session).
UPDATE delegation_assignments
SET policy = 'mixed'
WHERE policy = 'thompson'
  AND (
    EXISTS (
        SELECT 1
        FROM agent_runs r
        LEFT JOIN agent_sessions s ON s.id = r.session_id
        WHERE r.issue_id = delegation_assignments.issue_id
          AND coalesce(r.ended_at, 9223372036854775807) >= delegation_assignments.assigned_at - 60000
          AND (trim(coalesce(s.cli, '')) != '' OR trim(coalesce(r.agent, '')) != '')
          AND NOT (
              delegation_assignments.harness = 'gemini-cli'
              AND trim(coalesce(s.cli, '')) = ''
              AND lower(r.agent) LIKE '%gemini%'
              AND lower(r.agent) NOT LIKE '%antigravity%'
              AND lower(r.agent) NOT LIKE '%t3code%'
              AND lower(r.agent) NOT LIKE '%t3-code%'
          )
          AND (
              CASE
                  WHEN trim(coalesce(s.cli, '')) != '' THEN
                      CASE
                          WHEN lower(trim(s.cli)) IN ('claude', 'claude-code') THEN 'claude'
                          WHEN lower(trim(s.cli)) IN ('antigravity', 'agy', 't3', 't3code') THEN 'antigravity'
                          WHEN lower(trim(s.cli)) IN ('gemini-cli', 'gemini') THEN 'gemini-cli'
                          WHEN lower(trim(s.cli)) IN ('codex', 'openai-codex') THEN 'codex'
                          ELSE lower(trim(s.cli))
                      END
                  ELSE
                      CASE
                          WHEN lower(trim(r.agent)) = 'agy'
                              OR lower(r.agent) LIKE '%antigravity%'
                              OR lower(r.agent) LIKE '%t3code%'
                              OR lower(r.agent) LIKE '%t3-code%' THEN 'antigravity'
                          WHEN lower(r.agent) LIKE '%gemini-cli%' THEN 'gemini-cli'
                          WHEN lower(r.agent) LIKE '%gemini%' THEN 'antigravity'
                          WHEN lower(r.agent) LIKE '%codex%' THEN 'codex'
                          WHEN lower(r.agent) LIKE '%opencode%' THEN 'opencode'
                          WHEN lower(r.agent) LIKE '%cursor%' THEN 'cursor'
                          WHEN lower(r.agent) LIKE '%claude%'
                              OR lower(r.agent) LIKE '%anthropic%' THEN 'claude'
                          ELSE 'other'
                      END
              END
          ) != delegation_assignments.harness
    )
    OR EXISTS (
        SELECT 1
        FROM agent_sessions s
        WHERE s.issue_id = delegation_assignments.issue_id
          AND trim(coalesce(s.cli, '')) != ''
          AND s.started_at <= delegation_assignments.assigned_at + 60000
          AND s.last_seen_at >= delegation_assignments.assigned_at - 60000
          AND (
              CASE
                  WHEN lower(trim(s.cli)) IN ('claude', 'claude-code') THEN 'claude'
                  WHEN lower(trim(s.cli)) IN ('antigravity', 'agy', 't3', 't3code') THEN 'antigravity'
                  WHEN lower(trim(s.cli)) IN ('gemini-cli', 'gemini') THEN 'gemini-cli'
                  WHEN lower(trim(s.cli)) IN ('codex', 'openai-codex') THEN 'codex'
                  ELSE lower(trim(s.cli))
              END
          ) != delegation_assignments.harness
    )
    OR EXISTS (
        SELECT 1
        FROM issues i
        WHERE i.id = delegation_assignments.issue_id
          AND trim(coalesce(i.claimed_by, '')) != ''
          AND NOT (
              delegation_assignments.harness = 'gemini-cli'
              AND lower(i.claimed_by) LIKE '%gemini%'
              AND lower(i.claimed_by) NOT LIKE '%antigravity%'
              AND lower(i.claimed_by) NOT LIKE '%t3code%'
              AND lower(i.claimed_by) NOT LIKE '%t3-code%'
          )
          AND (
              CASE
                  WHEN lower(trim(i.claimed_by)) = 'agy'
                      OR lower(i.claimed_by) LIKE '%antigravity%'
                      OR lower(i.claimed_by) LIKE '%t3code%'
                      OR lower(i.claimed_by) LIKE '%t3-code%' THEN 'antigravity'
                  WHEN lower(i.claimed_by) LIKE '%gemini-cli%' THEN 'gemini-cli'
                  WHEN lower(i.claimed_by) LIKE '%gemini%' THEN 'antigravity'
                  WHEN lower(i.claimed_by) LIKE '%codex%' THEN 'codex'
                  WHEN lower(i.claimed_by) LIKE '%opencode%' THEN 'opencode'
                  WHEN lower(i.claimed_by) LIKE '%cursor%' THEN 'cursor'
                  WHEN lower(i.claimed_by) LIKE '%claude%'
                      OR lower(i.claimed_by) LIKE '%anthropic%' THEN 'claude'
                  ELSE 'other'
              END
          ) != delegation_assignments.harness
    )
  );
