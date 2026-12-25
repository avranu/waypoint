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

-- Quarantine previously imported mirror-account PR review comments that were
-- not explicitly approved in outside_pr_text and are not from an allowlisted
-- trusted relayed review bot (same pattern as 0079_outside_pulls.sql).
-- Clearing body and setting gone_at hides them from all readers immediately;
-- the next syncReviewComments re-screens them against the forge and restores
-- trusted comments with their verdicts intact.
UPDATE review_comments
SET body = '',
    bot = 0,
    gone_at = coalesce(gone_at, CAST(strftime('%s', 'now') AS INTEGER) * 1000)
WHERE kind != 'finding' AND finding_id IS NULL
  AND EXISTS (
      SELECT 1 FROM pull_requests p
      JOIN forges g ON g.id = p.forge_id AND g.mirror_account != ''
      WHERE p.id = review_comments.pr_id
        AND lower(review_comments.author) = lower(g.mirror_account)
  )
  AND NOT EXISTS (
      SELECT 1 FROM outside_pr_text o
      WHERE o.pr_id = review_comments.pr_id AND o.state = 'approved' AND o.external_id != ''
        AND (o.external_id = review_comments.ext_id
             OR (review_comments.kind = 'relayed' AND review_comments.ext_id LIKE o.external_id || '.%'))
  )
  AND NOT (
      review_comments.relay_author != ''
      AND EXISTS (
          SELECT 1 FROM json_each(coalesce(
              (SELECT value FROM server_settings WHERE key = 'trusted_relayed_review_bots' AND trim(value) != '' AND json_valid(value) AND json_type(value) = 'array'),
              '["coderabbitai[bot]"]'
          )) WHERE lower(trim(value)) = lower(review_comments.relay_author)
      )
  );

-- Name the reviewer behind history rows the mirror posted before the relay
-- columns, from the header at the start of the stored excerpt, and recompute
-- bot from the trusted relayed review-bot allowlist so pre-upgrade human
-- reviews (stored with bot=1 while mirror_account was listed as an agent)
-- hold merges and count as people again.
WITH head(forge, tail) AS (
    SELECT f.column1, ' ' || v.column1 || ' on ' || f.column2 || p.column1
    FROM (VALUES ('reviewed'), ('commented'), ('replied'), ('approved'), ('requested changes')) v,
         (VALUES ('github', 'GitHub'), ('forgejo', 'Forgejo')) f,
         (VALUES (':'), ('.')) p
), mirrored AS (
    SELECT e.id, substr(e.body, 3, instr(substr(e.body, 3), '**') - 1) AS author,
        substr(e.body, 4 + instr(substr(e.body, 3), '**')) AS rest
    FROM pr_events e
    JOIN pull_requests pr ON pr.id = e.pr_id
    JOIN forges g ON g.id = pr.forge_id AND g.mirror_account != ''
    WHERE lower(e.actor) = lower(g.mirror_account)
      AND substr(e.body, 1, 2) = '**' AND instr(substr(e.body, 3), '**') > 1
), named AS (
    SELECT m.id, m.author, head.forge
    FROM mirrored m JOIN head ON substr(m.rest, 1, length(head.tail)) = head.tail
)
UPDATE pr_events
SET relay_author = named.author,
    relayed_from = named.forge,
    bot = CASE WHEN EXISTS (
        SELECT 1 FROM json_each(coalesce(
            (SELECT value FROM server_settings WHERE key = 'trusted_relayed_review_bots' AND trim(value) != '' AND json_valid(value) AND json_type(value) = 'array'),
            '["coderabbitai[bot]"]'
        )) WHERE lower(trim(value)) = lower(named.author)
    ) THEN 1 ELSE 0 END
FROM named WHERE pr_events.id = named.id;

-- Tag remaining unattributed historical mirror history rows (blanked or
-- headerless bodies) with relayed_from='mirror' so transport rows never
-- masquerade as human reviewers or permanently wedge changesRequestedBy.
UPDATE pr_events
SET relayed_from = 'mirror'
WHERE relay_author = '' AND relayed_from = ''
  AND EXISTS (
      SELECT 1 FROM pull_requests pr
      JOIN forges g ON g.id = pr.forge_id AND g.mirror_account != ''
      WHERE pr.id = pr_events.pr_id
        AND lower(pr_events.actor) = lower(g.mirror_account)
  );
