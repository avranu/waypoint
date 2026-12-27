-- Covering partial indexes on agent_sessions for allowedCheckoutQ,
-- escapeMachinePlacesSQL, and sessionPlacesSQL (WP-2947).
--
-- Previously:
-- 1. allowedCheckoutQ fell back to agent_sessions_cwd(user_id=?) because
--    agent_sessions_cwd uses BINARY collation while the query filters
--    machine = ? COLLATE NOCASE AND repo = ? COLLATE NOCASE AND root != '',
--    scanning every session row for the user with main-table seeks and a
--    temp B-tree for GROUP BY.
-- 2. escapeMachinePlacesSQL and sessionPlacesSQL fell back to
--    agent_sessions_nonworktree(user_id, last_seen_at), scanning every
--    non-worktree session across all machines with main-table seeks for
--    machine, project_id, repo, and cwd.
--
-- agent_sessions_nonworktree_machine covers escapeMachinePlacesSQL (seeking on
-- user_id + machine COLLATE NOCASE), sessionPlacesSQL (seeking on user_id), and
-- collector_health's non-worktree repo scan — superseding
-- agent_sessions_nonworktree (0230), which is dropped here so last_seen_at
-- updates do not maintain two overlapping non-worktree partial indexes.
-- agent_sessions_checkout_lookup covers allowedCheckoutQ and satisfies
-- GROUP BY root in index order without a temp B-tree.
CREATE INDEX IF NOT EXISTS agent_sessions_checkout_lookup
    ON agent_sessions(user_id, machine COLLATE NOCASE, repo COLLATE NOCASE, root, last_seen_at)
    WHERE root != '';

CREATE INDEX IF NOT EXISTS agent_sessions_nonworktree_machine
    ON agent_sessions(user_id, machine COLLATE NOCASE, project_id, repo, cwd, last_seen_at)
    WHERE worktree = 0 AND cwd != '';

DROP INDEX IF EXISTS agent_sessions_nonworktree;
