-- Record which harness's delegation instructions were rendered for each drawn
-- task so per-harness estimates never pool different instructions and audit
-- history shows which variant was served (WP-2260).
ALTER TABLE delegation_assignments ADD COLUMN harness TEXT NOT NULL DEFAULT '';

-- Backfill pre-existing rows from the issue's earliest session CLI or
-- issues.claimed_by so prior non-Claude draws don't pollute Claude's partition.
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
        WHERE s.issue_id = delegation_assignments.issue_id AND trim(coalesce(s.cli, '')) != ''
        ORDER BY s.started_at ASC, s.id ASC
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
