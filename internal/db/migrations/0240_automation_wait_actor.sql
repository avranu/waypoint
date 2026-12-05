-- Watch-triggered automations (e.g. request_waiting) carry the triggering
-- actor's identity, token permissions, and automation depth when they fire
-- on timeout, so a restricted token or non-admin user cannot escalate to
-- SystemActor (WP-2190).
ALTER TABLE automation_waits ADD COLUMN actor_id INTEGER;
ALTER TABLE automation_waits ADD COLUMN permissions TEXT;
ALTER TABLE automation_waits ADD COLUMN depth INTEGER NOT NULL DEFAULT 0;

-- Cancel any pre-upgrade watch rows whose triggering actor and permissions
-- were not recorded so they cannot fire as unrestricted SystemActor after
-- upgrade.
UPDATE automation_waits
   SET resolved_at = CAST(strftime('%s', 'now') AS INTEGER) * 1000,
       outcome = 'cancelled'
 WHERE run_id IS NULL AND resolved_at IS NULL;

-- An auto-filed question is announced after a delay: keep the filing token's
-- permissions so its automations run with them.
ALTER TABLE requests ADD COLUMN filer_permissions TEXT;
