-- Covering partial indexes on agent_sessions for allowedCheckoutQ and
-- escapeMachinePlacesSQL (WP-2947).
--
-- Previously:
-- 1. allowedCheckoutQ fell back to agent_sessions_cwd(user_id=?) because
--    agent_sessions_cwd uses BINARY collation while the query filters
--    machine = ? COLLATE NOCASE AND repo = ? COLLATE NOCASE AND root != '',
--    scanning every session row for the user with main-table seeks and a
--    temp B-tree for GROUP BY (~10m32s across 1,260 calls in 50m on prod).
-- 2. escapeMachinePlacesSQL fell back to agent_sessions_nonworktree(user_id=?)
--    across all machines with main-table seeks for lower(machine), project_id,
--    repo, and cwd (up to 4.65s per call, driving persistent escapes due slow
--    warnings on eshu/legba).
--
-- Both narrow partial indexes are 100% index-covered (zero main-table seeks),
-- and agent_sessions_checkout_lookup also satisfies GROUP BY root in index
-- order without a temp B-tree.
CREATE INDEX IF NOT EXISTS agent_sessions_checkout_lookup
    ON agent_sessions(user_id, machine COLLATE NOCASE, repo COLLATE NOCASE, root, last_seen_at)
    WHERE root != '';

CREATE INDEX IF NOT EXISTS agent_sessions_nonworktree_machine
    ON agent_sessions(user_id, machine COLLATE NOCASE, project_id, repo, cwd, last_seen_at)
    WHERE worktree = 0 AND cwd != '';
