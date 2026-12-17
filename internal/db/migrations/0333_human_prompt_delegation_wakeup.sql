-- Preserve verified human-prompt provenance across T3 Code delegated-task
-- wakeups without recording wakeups as human prompts (WP-2536).
--
-- delegation_human_prompt_id remembers the session's uninterrupted verified
-- human prompt across Stop so T3 delegated-task wakeups can restore
-- active_human_prompt_id while idle writes after Stop remain fail-closed.
ALTER TABLE agent_sessions ADD COLUMN delegation_human_prompt_id INTEGER REFERENCES session_human_prompts(id) ON DELETE SET NULL;

-- Clear bogus verified-prompt links previously recorded from T3 Code
-- delegated-task wakeups. session_human_prompts itself stays immutable.
UPDATE agent_sessions
SET active_human_prompt_id = NULL
WHERE active_human_prompt_id IN (
    SELECT id FROM session_human_prompts
    WHERE body LIKE 'Delegated task node:delegated-task:%'
       OR (body LIKE '<user_request>%' AND ltrim(substr(body, 15), char(9, 10, 13, 32)) LIKE 'Delegated task node:delegated-task:%')
       OR body LIKE 'Delegated task % in child thread % [completed]%'
       OR body LIKE 'Delegated task % in child thread % [failed]%'
       OR body LIKE 'Delegated task % in child thread % [cancelled]%'
);

-- Backfill delegation_human_prompt_id for in-flight live sessions so a Stop
-- followed by a delegated-task wakeup immediately after upgrade preserves the
-- active verified human prompt.
UPDATE agent_sessions
SET delegation_human_prompt_id = active_human_prompt_id
WHERE active_human_prompt_id IS NOT NULL
  AND state NOT IN ('idle', 'ended')
  AND ended_at IS NULL;

UPDATE issues
SET human_prompt_id = NULL
WHERE human_prompt_id IN (
    SELECT id FROM session_human_prompts
    WHERE body LIKE 'Delegated task node:delegated-task:%'
       OR (body LIKE '<user_request>%' AND ltrim(substr(body, 15), char(9, 10, 13, 32)) LIKE 'Delegated task node:delegated-task:%')
       OR body LIKE 'Delegated task % in child thread % [completed]%'
       OR body LIKE 'Delegated task % in child thread % [failed]%'
       OR body LIKE 'Delegated task % in child thread % [cancelled]%'
);

UPDATE comments
SET human_prompt_id = NULL
WHERE human_prompt_id IN (
    SELECT id FROM session_human_prompts
    WHERE body LIKE 'Delegated task node:delegated-task:%'
       OR (body LIKE '<user_request>%' AND ltrim(substr(body, 15), char(9, 10, 13, 32)) LIKE 'Delegated task node:delegated-task:%')
       OR body LIKE 'Delegated task % in child thread % [completed]%'
       OR body LIKE 'Delegated task % in child thread % [failed]%'
       OR body LIKE 'Delegated task % in child thread % [cancelled]%'
);

UPDATE design_notes
SET human_prompt_id = NULL
WHERE human_prompt_id IN (
    SELECT id FROM session_human_prompts
    WHERE body LIKE 'Delegated task node:delegated-task:%'
       OR (body LIKE '<user_request>%' AND ltrim(substr(body, 15), char(9, 10, 13, 32)) LIKE 'Delegated task node:delegated-task:%')
       OR body LIKE 'Delegated task % in child thread % [completed]%'
       OR body LIKE 'Delegated task % in child thread % [failed]%'
       OR body LIKE 'Delegated task % in child thread % [cancelled]%'
);

UPDATE design_revisions
SET human_prompt_id = NULL
WHERE human_prompt_id IN (
    SELECT id FROM session_human_prompts
    WHERE body LIKE 'Delegated task node:delegated-task:%'
       OR (body LIKE '<user_request>%' AND ltrim(substr(body, 15), char(9, 10, 13, 32)) LIKE 'Delegated task node:delegated-task:%')
       OR body LIKE 'Delegated task % in child thread % [completed]%'
       OR body LIKE 'Delegated task % in child thread % [failed]%'
       OR body LIKE 'Delegated task % in child thread % [cancelled]%'
);

UPDATE pages
SET human_prompt_id = NULL
WHERE human_prompt_id IN (
    SELECT id FROM session_human_prompts
    WHERE body LIKE 'Delegated task node:delegated-task:%'
       OR (body LIKE '<user_request>%' AND ltrim(substr(body, 15), char(9, 10, 13, 32)) LIKE 'Delegated task node:delegated-task:%')
       OR body LIKE 'Delegated task % in child thread % [completed]%'
       OR body LIKE 'Delegated task % in child thread % [failed]%'
       OR body LIKE 'Delegated task % in child thread % [cancelled]%'
);
