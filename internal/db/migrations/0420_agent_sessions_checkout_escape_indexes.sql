-- Covering partial indexes on agent_sessions for allowedCheckoutQ,
-- escapeMachinePlacesSQL, sessionPlacesSQL, and collector_health (WP-2947).
--
-- Trade-off: agent_sessions_nonworktree_machine replaces the narrower 2-column
-- agent_sessions_nonworktree(user_id, last_seen_at) (0230) with a 6-column
-- covering index, and agent_sessions_checkout_lookup adds a partial index for
-- root != '' rows. Both include last_seen_at, so heartbeats maintain wider /
-- additional B-tree entries (write amplification is unmeasured here) in
-- exchange for covering index reads without main-table seeks or temp B-tree
-- GROUP BY.
CREATE INDEX IF NOT EXISTS agent_sessions_checkout_lookup
    ON agent_sessions(user_id, machine COLLATE NOCASE, repo COLLATE NOCASE, root, last_seen_at)
    WHERE root != '';

CREATE INDEX IF NOT EXISTS agent_sessions_nonworktree_machine
    ON agent_sessions(user_id, machine COLLATE NOCASE, project_id, repo, cwd, last_seen_at)
    WHERE worktree = 0 AND cwd != '';

DROP INDEX IF EXISTS agent_sessions_nonworktree;
