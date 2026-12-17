-- Record wp scout fan-out and verification telemetry on runner-executed
-- code audits so wp audit show and the API expose it transparently (WP-2400).
ALTER TABLE code_audits ADD COLUMN scout TEXT NOT NULL DEFAULT '';
