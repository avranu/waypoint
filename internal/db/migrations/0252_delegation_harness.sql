-- Record which CLI harness received each delegation trial assignment so
-- per-harness guidance changes don't pollute Claude's A/B baseline and trial
-- history shows which variant was served (WP-2260).
ALTER TABLE delegation_assignments ADD COLUMN harness TEXT NOT NULL DEFAULT '';

-- Index agent_sessions(issue_id) and issue-claim session_events so the
-- backfill's per-issue lookups (and future queries) avoid full-table scans.
CREATE INDEX IF NOT EXISTS agent_sessions_issue ON agent_sessions(issue_id) WHERE issue_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS session_events_issue_claim ON session_events(ref_id, created_at) WHERE ref_type = 'issue' AND kind = 'claimed';

-- Backfill pre-existing rows from durable draw-time evidence so prior
-- non-Claude draws don't pollute Claude's partition even after shipping or
-- releasing clears issues.claimed_by or a session later moves to another task.
-- The ±60000 ms (60 s) slack around assigned_at accommodates clock skew and
-- the brief gap between claimIssueTx / session writes and IssueArms drawing
-- the delegation arm:
--   1. agent_runs covering assigned_at (immutable issue_id/session_id; joins
--      agent_sessions for session-backed runs, falls back to agent_runs.agent),
--   2. session_events (immutable kind='claimed', ref_type='issue') active at
--      assigned_at (handles sessions that later moved to another issue),
--   3. agent_sessions covering assigned_at for sessions without claim events,
--   4. issues.claimed_by when still set and that claim began by the draw
--      (claimed_at within the slack of assigned_at, and not after
--      resolution), so a later re-claim never lends its harness to an older
--      draw; else 'unknown' (explicitly recording evidence-free rows as
--      unattributed so they never silently pollute Claude's partition).
UPDATE delegation_assignments
SET harness = coalesce(
    (
        SELECT CASE
            WHEN trim(coalesce(s.cli, '')) != '' AND lower(trim(s.cli)) != 'unknown' THEN
                CASE
                    WHEN lower(trim(s.cli)) IN ('claude', 'claude-code') THEN 'claude'
                    WHEN lower(trim(s.cli)) IN ('antigravity', 'agy', 't3', 't3code') THEN 'antigravity'
                    WHEN lower(trim(s.cli)) IN ('gemini-cli', 'gemini') THEN 'gemini-cli'
                    WHEN lower(trim(s.cli)) IN ('codex', 'openai-codex') THEN 'codex'
                    ELSE lower(trim(s.cli))
                END
            WHEN trim(coalesce(r.agent, '')) != '' AND lower(trim(r.agent)) != 'mcp' THEN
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
          AND (
              (trim(coalesce(s.cli, '')) != '' AND lower(trim(s.cli)) != 'unknown')
              OR (trim(coalesce(r.agent, '')) != '' AND lower(trim(r.agent)) != 'mcp')
          )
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
        FROM session_events e
        JOIN agent_sessions s ON s.id = e.session_id
        WHERE e.kind = 'claimed'
          AND e.ref_type = 'issue'
          AND e.ref_id = delegation_assignments.issue_id
          AND trim(coalesce(s.cli, '')) != ''
          AND lower(trim(s.cli)) != 'unknown'
          AND e.created_at <= delegation_assignments.assigned_at + 60000
          AND s.last_seen_at >= delegation_assignments.assigned_at - 60000
          AND NOT EXISTS (
              SELECT 1
              FROM session_events e2
              WHERE e2.session_id = e.session_id
                AND e2.kind = 'claimed'
                AND e2.ref_type = 'issue'
                AND e2.ref_id != e.ref_id
                AND e2.created_at > e.created_at
                AND e2.created_at < delegation_assignments.assigned_at - 60000
          )
        ORDER BY abs(e.created_at - delegation_assignments.assigned_at) ASC, e.id DESC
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
          AND lower(trim(s.cli)) != 'unknown'
          AND s.started_at <= delegation_assignments.assigned_at + 60000
          AND s.last_seen_at >= delegation_assignments.assigned_at - 60000
          AND NOT EXISTS (
              SELECT 1
              FROM session_events e
              WHERE e.session_id = s.id
                AND e.kind = 'claimed'
                AND e.ref_type = 'issue'
          )
        ORDER BY abs(s.started_at - delegation_assignments.assigned_at) ASC, s.id DESC
        LIMIT 1
    ),
    (
        SELECT CASE
            WHEN trim(coalesce(i.claimed_by, '')) = '' OR lower(trim(i.claimed_by)) = 'mcp' THEN NULL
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
          AND i.claimed_at IS NOT NULL
          AND i.claimed_at <= delegation_assignments.assigned_at + 60000
          AND (i.resolved_at IS NULL OR i.claimed_at <= i.resolved_at)
    ),
    'unknown'
)
WHERE harness = '';

-- Mark pre-existing thompson rows 'mixed' whenever any overlapping or later
-- agent_runs row, issue-claim session_events row, overlapping agent_sessions
-- row (without claim events), or non-empty issues.claimed_by on the same issue
-- points to a different harness than the backfilled harness (excluding a
-- generic Gemini model name claimed inside a gemini-cli session, or a claim
-- whose agent identity belongs to a session/run already attributed to the draw
-- harness via s.cli).
-- "Later" ends when the task resolved: the trial's outcome window closes at
-- issues.resolved_at (cleared on reopening), so a run, claim event or current
-- claim that began after resolution (a follow-up, a post-merge review, a
-- re-claim of a closed task) is not a takeover during the trial and never
-- drops a clean row from the per-harness estimates.
UPDATE delegation_assignments
SET policy = 'mixed'
WHERE policy = 'thompson'
  AND harness != 'unknown'
  AND (
    EXISTS (
        SELECT 1
        FROM agent_runs r
        LEFT JOIN agent_sessions s ON s.id = r.session_id
        WHERE r.issue_id = delegation_assignments.issue_id
          AND coalesce(r.ended_at, 9223372036854775807) >= delegation_assignments.assigned_at - 60000
          AND r.started_at <= coalesce(
              (SELECT i.resolved_at FROM issues i WHERE i.id = delegation_assignments.issue_id),
              9223372036854775807)
          AND (
              (trim(coalesce(s.cli, '')) != '' AND lower(trim(s.cli)) != 'unknown')
              OR (trim(coalesce(r.agent, '')) != '' AND lower(trim(r.agent)) != 'mcp')
          )
          AND NOT (
              delegation_assignments.harness = 'gemini-cli'
              AND (trim(coalesce(s.cli, '')) = '' OR lower(trim(s.cli)) = 'unknown')
              AND lower(r.agent) LIKE '%gemini%'
              AND lower(r.agent) NOT LIKE '%antigravity%'
              AND lower(r.agent) NOT LIKE '%t3code%'
              AND lower(r.agent) NOT LIKE '%t3-code%'
          )
          AND (
              CASE
                  WHEN trim(coalesce(s.cli, '')) != '' AND lower(trim(s.cli)) != 'unknown' THEN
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
        FROM session_events e
        JOIN agent_sessions s ON s.id = e.session_id
        WHERE e.kind = 'claimed'
          AND e.ref_type = 'issue'
          AND e.ref_id = delegation_assignments.issue_id
          AND trim(coalesce(s.cli, '')) != ''
          AND lower(trim(s.cli)) != 'unknown'
          AND s.last_seen_at >= delegation_assignments.assigned_at - 60000
          AND e.created_at <= coalesce(
              (SELECT i.resolved_at FROM issues i WHERE i.id = delegation_assignments.issue_id),
              9223372036854775807)
          AND NOT EXISTS (
              SELECT 1
              FROM session_events e2
              WHERE e2.session_id = e.session_id
                AND e2.kind = 'claimed'
                AND e2.ref_type = 'issue'
                AND e2.ref_id != e.ref_id
                AND e2.created_at > e.created_at
                AND e2.created_at < delegation_assignments.assigned_at - 60000
          )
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
        FROM agent_sessions s
        WHERE s.issue_id = delegation_assignments.issue_id
          AND trim(coalesce(s.cli, '')) != ''
          AND lower(trim(s.cli)) != 'unknown'
          AND s.started_at <= delegation_assignments.assigned_at + 60000
          AND s.last_seen_at >= delegation_assignments.assigned_at - 60000
          AND NOT EXISTS (
              SELECT 1
              FROM session_events e
              WHERE e.session_id = s.id
                AND e.kind = 'claimed'
                AND e.ref_type = 'issue'
          )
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
          AND lower(trim(i.claimed_by)) != 'mcp'
          AND (i.resolved_at IS NULL OR (i.claimed_at IS NOT NULL AND i.claimed_at <= i.resolved_at))
          AND NOT (
              delegation_assignments.harness = 'gemini-cli'
              AND lower(i.claimed_by) LIKE '%gemini%'
              AND lower(i.claimed_by) NOT LIKE '%antigravity%'
              AND lower(i.claimed_by) NOT LIKE '%t3code%'
              AND lower(i.claimed_by) NOT LIKE '%t3-code%'
          )
          AND NOT EXISTS (
              SELECT 1
              FROM agent_runs r
              JOIN agent_sessions s ON s.id = r.session_id
              WHERE r.issue_id = i.id
                AND coalesce(r.ended_at, 9223372036854775807) >= delegation_assignments.assigned_at - 60000
                AND r.started_at <= coalesce(i.resolved_at, 9223372036854775807)
                AND lower(trim(coalesce(r.agent, ''))) = lower(trim(i.claimed_by))
                AND trim(coalesce(s.cli, '')) != ''
                AND lower(trim(s.cli)) != 'unknown'
                AND (
                    CASE
                        WHEN lower(trim(s.cli)) IN ('claude', 'claude-code') THEN 'claude'
                        WHEN lower(trim(s.cli)) IN ('antigravity', 'agy', 't3', 't3code') THEN 'antigravity'
                        WHEN lower(trim(s.cli)) IN ('gemini-cli', 'gemini') THEN 'gemini-cli'
                        WHEN lower(trim(s.cli)) IN ('codex', 'openai-codex') THEN 'codex'
                        ELSE lower(trim(s.cli))
                    END
                ) = delegation_assignments.harness
          )
          AND NOT EXISTS (
              SELECT 1
              FROM agent_sessions s
              WHERE s.issue_id = i.id
                AND s.started_at <= delegation_assignments.assigned_at + 60000
                AND s.last_seen_at >= delegation_assignments.assigned_at - 60000
                AND lower(trim(coalesce(s.agent, ''))) = lower(trim(i.claimed_by))
                AND trim(coalesce(s.cli, '')) != ''
                AND lower(trim(s.cli)) != 'unknown'
                AND (
                    CASE
                        WHEN lower(trim(s.cli)) IN ('claude', 'claude-code') THEN 'claude'
                        WHEN lower(trim(s.cli)) IN ('antigravity', 'agy', 't3', 't3code') THEN 'antigravity'
                        WHEN lower(trim(s.cli)) IN ('gemini-cli', 'gemini') THEN 'gemini-cli'
                        WHEN lower(trim(s.cli)) IN ('codex', 'openai-codex') THEN 'codex'
                        ELSE lower(trim(s.cli))
                    END
                ) = delegation_assignments.harness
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
