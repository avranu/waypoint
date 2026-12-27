-- Record the source forge kind for mirror-relayed outside items, comments,
-- and PR history events so mapping a native login on a mirror forge never
-- auto-releases held text relayed from another forge, and distinct mirrored
-- reviewers never collapse under actor=mirror (WP-2705).
ALTER TABLE issues ADD COLUMN outside_relayed_from TEXT NOT NULL DEFAULT '';
ALTER TABLE outside_text ADD COLUMN relayed_from TEXT NOT NULL DEFAULT '';
ALTER TABLE outside_pr_text ADD COLUMN relayed_from TEXT NOT NULL DEFAULT '';
ALTER TABLE pr_events ADD COLUMN relay_author TEXT NOT NULL DEFAULT '';
ALTER TABLE pr_events ADD COLUMN relayed_from TEXT NOT NULL DEFAULT '';
ALTER TABLE review_comments ADD COLUMN relayed_from TEXT NOT NULL DEFAULT '';
-- Set on an item that was published and then quarantined: the drafts under it
-- were never waiting on it, so releasing it publishes it alone.
ALTER TABLE issues ADD COLUMN outside_quarantined INTEGER NOT NULL DEFAULT 0;
-- Set on an issue explicitly approved from outside by a person (PublishIssue
-- or ApproveOutside of an OutsideIssueEdit) and cleared whenever forge sync
-- overwrites its title or description, so an earlier approval never exempts a
-- later unapproved mirror overwrite.
ALTER TABLE issues ADD COLUMN outside_approved INTEGER NOT NULL DEFAULT 0;
-- Set on a forge comment explicitly approved from outside by a person, so
-- per-comment approval survives mirror quarantine without leaking to other
-- unapproved mirror comments on the same issue.
ALTER TABLE comments ADD COLUMN outside_approved INTEGER NOT NULL DEFAULT 0;
-- Set on a pull request whose mirror review comments were blanked or let in
-- and still owe an authoritative forge re-read (ListOutsidePR,
-- RefreshPullRequests, and fail-closed merge readiness check this flag).
ALTER TABLE pull_requests ADD COLUMN reread_comments INTEGER NOT NULL DEFAULT 0;

-- Arm the one-time Go reconciliation engine (Service.ReconcileMirrorImports,
-- run synchronously and fail-closed in cmd/waypoint before serving) whenever
-- any forge already has a mirror_account configured, instead of duplicating
-- markdown/relay-header parsing and approval matching in raw SQL here.
INSERT INTO server_settings(key, value)
SELECT 'mirror_rescreen_pending', '0416'
WHERE EXISTS (SELECT 1 FROM forges WHERE mirror_account != '')
ON CONFLICT(key) DO UPDATE SET value = excluded.value;
