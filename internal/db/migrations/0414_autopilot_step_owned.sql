-- Record whether autopilot owned the session at the moment a step was created,
-- so post-step human questions in an autopilot session keep autopilot's runaway
-- breaker on while pre-step takeovers (via keep, empty prompt, or normal prompt)
-- stay exempt even if the person types again later (WP-2850, audit #6214.1).
ALTER TABLE autopilot_steps ADD COLUMN owned INTEGER;

-- Backfill live steps present at migration time whose ownership at step
-- creation is unambiguous from columns alone:
--   * owned = 1: born from autopilot and untouched since next_session_at
--   * owned = 0: manual session, or latest human typed_at precedes created_at
-- Live steps where born.next_session is set and typed_at >= created_at stay
-- NULL so Go's autopilotOwnedAtStepCreation can classify pre-step prompt
-- events with the exact ownPrompt / non_human / typed_prompts rules instead
-- of approximating them in SQL (WP-2850, audit #6412.1).
UPDATE autopilot_steps
SET owned = CASE
    WHEN EXISTS (
        SELECT 1
        FROM autopilot_steps born
        JOIN agent_sessions x ON x.id = born.next_session
        WHERE born.next_session = autopilot_steps.session_id
          AND (x.typed_at IS NULL OR x.typed_at < born.next_session_at)
    ) THEN 1
    WHEN NOT EXISTS (
        SELECT 1
        FROM autopilot_steps born
        JOIN agent_sessions x ON x.id = born.next_session
        WHERE born.next_session = autopilot_steps.session_id
          AND born.next_session_at IS NOT NULL
          AND x.typed_at >= born.next_session_at
          AND x.typed_at >= autopilot_steps.created_at
    ) THEN 0
    ELSE NULL
END
WHERE session_id IS NOT NULL
  AND state IN ('due', 'waiting', 'starting')
  AND owned IS NULL;

