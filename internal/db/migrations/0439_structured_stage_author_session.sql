-- Track submitting/failing stage author attribution in a dedicated relational
-- column instead of synthetic entries inside reflexion_json (WP-2679).
ALTER TABLE structured_stage_runs ADD COLUMN author_session_id INTEGER REFERENCES agent_sessions(id) ON DELETE SET NULL;

UPDATE structured_stage_runs
SET author_session_id = session_id
WHERE state IN ('reviewing', 'failed') AND session_id IS NOT NULL AND author_session_id IS NULL;

CREATE INDEX idx_ssr_session ON structured_stage_runs(session_id) WHERE session_id IS NOT NULL;
CREATE INDEX idx_ssr_author_session ON structured_stage_runs(author_session_id) WHERE author_session_id IS NOT NULL;
