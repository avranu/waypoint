-- WP-2897: Partial index for bug/bugfix issues queried by escapesDueSQL.
CREATE INDEX IF NOT EXISTS issues_project_bug
    ON issues(project_id, id)
    WHERE type = 'bug' OR category = 'bugfix';
