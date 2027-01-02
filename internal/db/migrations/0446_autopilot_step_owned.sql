-- Record whether autopilot owned the session at the moment a step was created,
-- so post-step human questions in an autopilot session keep autopilot's runaway
-- breaker on while pre-step takeovers (via keep, empty prompt, or normal prompt)
-- stay exempt even if the person types again later (WP-2850, audit #6214.1).
ALTER TABLE autopilot_steps ADD COLUMN owned INTEGER;

-- Record transcript harness provenance on usage_hours and usage_sessions so
-- unregistered, runner, and CLI-header non-Claude sessions (e.g. Antigravity
-- 3P Claude with bare conversation UUIDs) never count toward Claude's hourly
-- USD runaway breaker (WP-2850, audit #6565.1).
ALTER TABLE usage_hours ADD COLUMN harness TEXT NOT NULL DEFAULT '';
ALTER TABLE usage_sessions ADD COLUMN harness TEXT NOT NULL DEFAULT '';

-- Backfill live steps present at migration time from live autopilotOwns so
-- pre-0414 untouched autopilot steps get owned=1 and keep it across any
-- post-deploy human prompts. Pre-0414 schema does not preserve pre-step /keep
-- or empty-prompt takeovers once typed_at is overwritten, so live autopilotOwns
-- is the only lossless signal at deploy time; all post-0414 steps snapshot
-- owned directly in putStep (WP-2850).
UPDATE autopilot_steps
SET owned = CASE
    WHEN EXISTS (
        SELECT 1
        FROM autopilot_steps born
        JOIN agent_sessions x ON x.id = born.next_session
        WHERE born.next_session = autopilot_steps.session_id
          AND (x.typed_at IS NULL OR x.typed_at < born.next_session_at)
    ) THEN 1
    ELSE 0
END
WHERE session_id IS NOT NULL
  AND state IN ('due', 'waiting', 'starting')
  AND owned IS NULL;

