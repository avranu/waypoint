-- Record which harness's delegation instructions were rendered for each drawn
-- task so per-harness estimates never pool different instructions and audit
-- history shows which variant was served (WP-2260).
ALTER TABLE delegation_assignments ADD COLUMN harness TEXT NOT NULL DEFAULT '';

-- Backfill pre-existing rows from a session covering assigned_at (or, when
-- none covered draw time, issues.claimed_by) so prior non-Claude draws don't
-- pollute Claude's partition.
UPDATE delegation_assignments
SET harness = coalesce(
    (
        SELECT CASE
            WHEN lower(trim(s.cli)) IN ('claude', 'claude-code') THEN 'claude'
            WHEN lower(trim(s.cli)) IN ('antigravity', 'agy', 't3', 't3code') THEN 'antigravity'
            WHEN lower(trim(s.cli)) IN ('gemini-cli', 'gemini') THEN 'gemini-cli'
            WHEN lower(trim(s.cli)) IN ('codex', 'openai-codex') THEN 'codex'
            WHEN lower(trim(s.cli)) != '' THEN lower(trim(s.cli))
            ELSE NULL
        END
        FROM agent_sessions s
        WHERE s.issue_id = delegation_assignments.issue_id
          AND trim(coalesce(s.cli, '')) != ''
          AND s.started_at <= delegation_assignments.assigned_at + 60000
          AND s.last_seen_at >= delegation_assignments.assigned_at - 60000
        ORDER BY s.started_at DESC, s.id DESC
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

-- Mark pre-existing thompson rows 'mixed' whenever the drawer's harness is
-- ambiguous or mixed across harnesses: either multiple distinct harnesses had
-- sessions overlapping assigned_at, or the backfilled harness disagrees with a
-- non-empty issues.claimed_by harness (excluding a generic Gemini model name
-- claimed inside a gemini-cli session).
UPDATE delegation_assignments
SET policy = 'mixed'
WHERE policy = 'thompson'
  AND (
    (
        SELECT count(DISTINCT CASE
            WHEN lower(trim(s.cli)) IN ('claude', 'claude-code') THEN 'claude'
            WHEN lower(trim(s.cli)) IN ('antigravity', 'agy', 't3', 't3code') THEN 'antigravity'
            WHEN lower(trim(s.cli)) IN ('gemini-cli', 'gemini') THEN 'gemini-cli'
            WHEN lower(trim(s.cli)) IN ('codex', 'openai-codex') THEN 'codex'
            ELSE lower(trim(s.cli))
        END)
        FROM agent_sessions s
        WHERE s.issue_id = delegation_assignments.issue_id
          AND trim(coalesce(s.cli, '')) != ''
          AND s.started_at <= delegation_assignments.assigned_at + 60000
          AND s.last_seen_at >= delegation_assignments.assigned_at - 60000
    ) > 1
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
