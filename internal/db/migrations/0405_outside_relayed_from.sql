-- Record the source forge kind for mirror-relayed outside items, comments,
-- and PR history events so mapping a native login on a mirror forge never
-- auto-releases held text relayed from another forge, and distinct mirrored
-- reviewers never collapse under actor=mirror (WP-2705).
ALTER TABLE issues ADD COLUMN outside_relayed_from TEXT NOT NULL DEFAULT '';
ALTER TABLE outside_text ADD COLUMN relayed_from TEXT NOT NULL DEFAULT '';
ALTER TABLE outside_pr_text ADD COLUMN relayed_from TEXT NOT NULL DEFAULT '';
ALTER TABLE pr_events ADD COLUMN relay_author TEXT NOT NULL DEFAULT '';
ALTER TABLE pr_events ADD COLUMN relayed_from TEXT NOT NULL DEFAULT '';

-- Quarantine previously laundered mirror-forge issues and comments that were
-- imported while mirror_account was trusted in forge_people and never
-- explicitly approved by a person (same pattern as 0077_outside_text.sql).
-- Resetting last_synced_at causes SyncRepo to re-read them: mapped source-forge
-- humans are immediately released while strangers stay held.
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
             OR instr(ltrim(issues.description), '_Opened on GitHub by **') = 1)
  )
  AND NOT EXISTS (
      SELECT 1 FROM audit_log a
      WHERE a.action = 'outside.approve' AND a.target_type = 'issue' AND a.target_id = issues.id
        AND (a.detail LIKE 'approved an issue %' OR a.detail LIKE 'approved a new title and description %')
  );

CREATE TEMP TABLE wp2705_mirror_comments AS
SELECT c.id AS comment_id, c.issue_id, l.forge_id, l.external_id, l.url, c.external_author, c.body, c.created_at, c.updated_at
FROM comments c
JOIN comment_links l ON l.comment_id = c.id AND l.origin = 1
JOIN forges f ON f.id = l.forge_id AND f.mirror_account != ''
WHERE lower(c.external_author) = lower(f.mirror_account)
  AND (lower(c.agent) = 'forge/' || lower(f.mirror_account)
       OR NOT EXISTS (
           SELECT 1 FROM audit_log a
           WHERE a.action = 'outside.approve' AND a.target_type = 'issue' AND a.target_id = c.issue_id
             AND a.created_at >= c.created_at
             AND lower(a.detail) IN (
                 'approved a comment by ' || lower(c.external_author) || ' from outside',
                 'approved an edit to a comment by ' || lower(c.external_author) || ' from outside'
             )
       ));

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
