-- Indexes for resettlePrepAgents (internal/core/prep_agent.go): let SQLite walk
-- prep_agent runner jobs in descending id order without a temp B-tree sort and
-- check prep_trials(kind, job_id) by index instead of scanning prep_trials on
-- every 5-minute sweep.
CREATE INDEX IF NOT EXISTS prep_trials_kind_job
    ON prep_trials(kind, job_id);

CREATE INDEX IF NOT EXISTS runner_jobs_source_id_state
    ON runner_jobs(source, id, state);
