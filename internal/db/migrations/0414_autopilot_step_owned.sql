-- Record whether autopilot owned the session at the moment a step was created,
-- so post-step human questions in an autopilot session keep autopilot's runaway
-- breaker on while pre-step takeovers (via keep, empty prompt, or normal prompt)
-- stay exempt even if the person types again later (WP-2850, audit #6214.1).
ALTER TABLE autopilot_steps ADD COLUMN owned INTEGER;

-- Backfill live steps present at migration time so pre-0414 autopilot-owned
-- steps keep owned=1 across post-step prompts instead of staying NULL.
-- A step was autopilot-owned at creation when the session was born from
-- autopilot and had no human prompt between next_session_at and step creation:
-- either untouched since next_session_at, or the latest typed_at came at/after
-- created_at with no human prompt event in [next_session_at, created_at).
UPDATE autopilot_steps
SET owned = CASE
    WHEN EXISTS (
        SELECT 1
        FROM autopilot_steps born
        JOIN agent_sessions x ON x.id = born.next_session
        WHERE born.next_session = autopilot_steps.session_id
          AND (
              x.typed_at IS NULL
              OR x.typed_at < born.next_session_at
              OR (
                  born.next_session_at IS NOT NULL
                  AND x.typed_at >= autopilot_steps.created_at
                  AND NOT EXISTS (
                      SELECT 1
                      FROM session_events e
                      WHERE e.session_id = x.id
                        AND e.kind = 'prompt'
                        AND e.typed_kind = ''
                        AND e.created_at >= born.next_session_at
                        AND e.created_at < autopilot_steps.created_at
                  )
              )
          )
    ) THEN 1
    ELSE 0
END
WHERE session_id IS NOT NULL
  AND state IN ('due', 'waiting', 'starting')
  AND owned IS NULL;

