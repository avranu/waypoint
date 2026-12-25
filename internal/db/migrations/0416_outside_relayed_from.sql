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
-- Set on a forge comment explicitly approved from outside by a person, so
-- per-comment approval survives mirror quarantine without leaking to other
-- unapproved mirror comments on the same issue.
ALTER TABLE comments ADD COLUMN outside_approved INTEGER NOT NULL DEFAULT 0;

-- Quarantine previously laundered mirror-forge issues and comments that were
-- imported while mirror_account was trusted in forge_people and never
-- explicitly approved by a person (same pattern as 0077_outside_text.sql).
-- Provenance is the stored mirror-agent attribution; the description
-- header is only a fallback where that provenance is absent (a mirror once
-- mapped person-only imported with no agent). Resetting last_synced_at
-- causes SyncRepo to re-read them: mapped source-forge humans are released
-- while strangers stay held. The 'mirror_rescreen_pending' flag below makes
-- the server quarantine and re-read at startup
-- (Service.RescreenMirrorImports, run synchronously before serving)
-- instead of leaving it to the periodic sync.
UPDATE issues
SET draft = 1,
    outside = 1,
    outside_by = '',
    outside_forge = (
        SELECT r.forge_id FROM external_links el
        JOIN project_repos r ON r.project_id = issues.project_id AND lower(r.repo) = lower(el.repo)
        JOIN forges f ON f.id = r.forge_id AND f.mirror_account != ''
        WHERE el.issue_id = issues.id AND el.mirror = 1
        LIMIT 1
    ),
    outside_relayed_from = 'mirror',
    outside_quarantined = 1,
    text_agent = CASE WHEN EXISTS (
        SELECT 1 FROM external_links el
        JOIN project_repos r ON r.project_id = issues.project_id AND lower(r.repo) = lower(el.repo)
        JOIN forges f ON f.id = r.forge_id AND f.mirror_account != ''
        WHERE el.issue_id = issues.id AND el.mirror = 1
          AND lower(issues.text_agent) = 'forge/' || lower(f.mirror_account)
    ) THEN '' ELSE text_agent END,
    reporter_agent = CASE WHEN EXISTS (
        SELECT 1 FROM external_links el
        JOIN project_repos r ON r.project_id = issues.project_id AND lower(r.repo) = lower(el.repo)
        JOIN forges f ON f.id = r.forge_id AND f.mirror_account != ''
        WHERE el.issue_id = issues.id AND el.mirror = 1
          AND lower(issues.reporter_agent) = 'forge/' || lower(f.mirror_account)
    ) THEN '' ELSE reporter_agent END
WHERE draft = 0 AND outside = 0
  AND EXISTS (
      SELECT 1 FROM external_links el
      JOIN project_repos r ON r.project_id = issues.project_id AND lower(r.repo) = lower(el.repo)
      JOIN forges f ON f.id = r.forge_id AND f.mirror_account != ''
      WHERE el.issue_id = issues.id AND el.mirror = 1
        AND (lower(issues.text_agent) = 'forge/' || lower(f.mirror_account)
             OR lower(issues.reporter_agent) = 'forge/' || lower(f.mirror_account)
             OR (issues.text_agent = '' AND issues.reporter_agent = ''
                 AND instr(ltrim(issues.description, ' ' || char(9) || char(10) || char(13)), '_Opened on GitHub by **') = 1))
  )
  AND NOT EXISTS (
      SELECT 1 FROM audit_log a
      WHERE a.action = 'outside.approve' AND a.target_type = 'issue' AND a.target_id = issues.id
        AND (a.detail LIKE 'approved an issue %' OR a.detail LIKE 'approved a new title and description %')
  );

-- Quarantine pre-WP-2705 mirror-account issue comments that have not been
-- explicitly marked outside_approved = 1 (same fail-closed pattern as
-- 0077_outside_text.sql: audit_log does not carry comment_id, so guessing
-- per-comment legacy approvals from audit rows would risk promoting
-- unapproved stranger comments; held text stays visible to people for
-- re-approval). Their stored author is the mirror transport until the
-- resync rewrites it from the raw forge body; approval before then parses
-- the relay header (Service.letInOutside). Resetting last_synced_at below
-- plus the rescreen flag cause SyncRepo to re-release mapped source-forge
-- humans' comments while strangers remain held in outside_text.
CREATE TEMP TABLE wp2705_mirror_comments AS
SELECT c.id AS comment_id, c.issue_id, l.forge_id, l.external_id, l.url, c.external_author, c.body, c.created_at, c.updated_at
FROM comments c
JOIN comment_links l ON l.comment_id = c.id AND l.origin = 1
JOIN forges f ON f.id = l.forge_id AND f.mirror_account != ''
WHERE lower(c.external_author) = lower(f.mirror_account)
  AND c.outside_approved = 0;

INSERT OR IGNORE INTO outside_text(issue_id, forge_id, external_id, url, author, relayed_from, body, created_at, updated_at)
SELECT issue_id, forge_id, external_id, url, external_author, 'mirror', body, created_at, updated_at
FROM wp2705_mirror_comments;

UPDATE events SET new_value = ''
WHERE kind = 'issue.commented'
  AND json_extract(data, '$.comment_id') IN (SELECT comment_id FROM wp2705_mirror_comments);

DELETE FROM comments WHERE id IN (SELECT comment_id FROM wp2705_mirror_comments);

DELETE FROM issue_search WHERE rowid IN (SELECT DISTINCT issue_id FROM wp2705_mirror_comments);
INSERT INTO issue_search(rowid, key, title, body)
SELECT i.id, p.key || '-' || i.number, i.title,
    i.description || ' ' || coalesce((SELECT group_concat(c.body, ' ') FROM comments c WHERE c.issue_id = i.id), '')
FROM issues i JOIN projects p ON p.id = i.project_id
WHERE i.id IN (SELECT DISTINCT issue_id FROM wp2705_mirror_comments);

DROP TABLE wp2705_mirror_comments;

UPDATE project_repos SET last_synced_at = NULL
WHERE sync_issues = 1 AND forge_id IN (SELECT id FROM forges WHERE mirror_account != '');

-- PR history (pr_events) and review comments keep their stored bodies here:
-- relay_author/relayed_from for rows recorded before WP-2705 can only be
-- recovered by parsing relay headers out of excerpted text, which the Go
-- parsers used at runtime already do (parseRelay, parseStoredRelayHeader).
-- Duplicating that parsing in SQL diverged from runtime screening every
-- round (WP-2705 churn), so Service.backfillMirrorRelay does it once, in
-- Go, from RescreenMirrorImports — which the server runs synchronously
-- before it starts serving, so no request observes the unbackfilled rows
-- (changesRequestedBy also attributes parseable unattributed rows at read
-- time, in case the boot quarantine failed and the flag is left set).
INSERT INTO server_settings(key, value)
SELECT 'mirror_rescreen_pending', '0416'
WHERE EXISTS (SELECT 1 FROM forges WHERE mirror_account != '')
ON CONFLICT(key) DO UPDATE SET value = excluded.value;
