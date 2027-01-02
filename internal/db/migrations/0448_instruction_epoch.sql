-- Explicit instruction delivery epoch per session context window (WP-2869).
-- Replaces heuristic epoch detection over agent_instruction_deliveries so
-- SessionStart(compact|clear|startup) always starts a fresh epoch even when
-- zero instructions match, across millisecond boundaries, and inside batched
-- outbox replays.
ALTER TABLE agent_sessions ADD COLUMN instr_epoch INTEGER NOT NULL DEFAULT 0;
ALTER TABLE agent_instruction_deliveries ADD COLUMN epoch INTEGER NOT NULL DEFAULT 0;

-- Claim-time instruction delivery snapshot on runner_jobs so finish-time
-- RunnerJob telemetry records the exact instructions and revisions handed to
-- the runner rather than re-evaluating live instructions at job completion.
ALTER TABLE runner_jobs ADD COLUMN claimed_instructions TEXT NOT NULL DEFAULT '';
