-- Record whether autopilot owned the session at the moment a step was created,
-- so post-step human questions in an autopilot session keep autopilot's runaway
-- breaker on while pre-step takeovers (via keep, empty prompt, or normal prompt)
-- stay exempt even if the person types again later (WP-2850, audit #6214.1).
ALTER TABLE autopilot_steps ADD COLUMN owned INTEGER;
