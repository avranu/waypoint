-- Whether a finding's forge thread was resolved when Waypoint last read it
-- (WP-2379). The sync resolves an open finding only when its thread turns
-- resolved, not every time it reads a resolved thread, so a reopen in
-- Waypoint over a thread it couldn't reopen on the forge stays open.
ALTER TABLE bot_findings ADD COLUMN thread_resolved INTEGER NOT NULL DEFAULT 0;
