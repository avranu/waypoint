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
             OR instr(ltrim(issues.description, ' ' || char(9) || char(10) || char(13)), '_Opened on GitHub by **') = 1)
  )
  AND NOT EXISTS (
      SELECT 1 FROM audit_log a
      WHERE a.action = 'outside.approve' AND a.target_type = 'issue' AND a.target_id = issues.id
        AND (a.detail LIKE 'approved an issue %' OR a.detail LIKE 'approved a new title and description %')
  );

-- Quarantine pre-WP-2705 mirror-account issue comments that have not been
-- explicitly marked outside_approved = 1 (same fail-closed pattern as
-- 0077_outside_text.sql: audit_log does not carry comment_id, so guessing per-
-- comment legacy approvals from audit rows would risk promoting unapproved
-- stranger comments). Resetting last_synced_at below causes SyncRepo to
-- immediately re-release mapped source-forge humans' comments while strangers
-- remain safely held in outside_text for human approval.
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
    SELECT e.id, trim(substr(e.body, 3, instr(substr(e.body, 3), '**') - 1)) AS author,
        substr(e.body, 4 + instr(substr(e.body, 3), '**')) AS rest
    FROM pr_events e
    JOIN pull_requests pr ON pr.id = e.pr_id
    JOIN forges g ON g.id = pr.forge_id AND g.mirror_account != ''
    WHERE lower(e.actor) = lower(g.mirror_account)
      AND substr(e.body, 1, 2) = '**' AND instr(substr(e.body, 3), '**') > 1
), named AS (
    SELECT m.id, m.author, head.forge
    FROM mirrored m JOIN head
      ON substr(m.rest, 1, length(head.tail)) = head.tail
     AND (length(m.rest) = length(head.tail) OR substr(m.rest, length(head.tail) + 1, 1) = ' ')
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
FROM named WHERE pr_events.id = named.id AND named.author != '';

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

-- Backfill relay_author and relayed_from on pre-upgrade mirrored
-- review_comments from their leading relay header (both simple and inline
-- path headers), then from matching pr_events / relay_id / mirror counterparty
-- kind for rows that already recorded relay_author (such as split kind='relayed'
-- comments whose body omitted "on GitHub:"). This lets mapped source-forge
-- people and allowlisted bots survive upgrade with relayed_from intact.
WITH mirrored AS (
    SELECT c.id,
        trim(substr(c.body, 3, instr(substr(c.body, 3), '**') - 1)) AS author,
        substr(c.body, 4 + instr(substr(c.body, 3), '**')) AS rest
    FROM review_comments c
    JOIN pull_requests pr ON pr.id = c.pr_id
    JOIN forges g ON g.id = pr.forge_id AND g.mirror_account != ''
    WHERE c.kind != 'finding' AND c.finding_id IS NULL
      AND c.relayed_from = ''
      AND lower(c.author) = lower(g.mirror_account)
      AND substr(c.body, 1, 2) = '**' AND instr(substr(c.body, 3), '**') > 1
), simple_head(forge, tail) AS (
    SELECT f.column1, ' ' || v.column1 || ' on ' || f.column2 || p.column1
    FROM (VALUES ('reviewed'), ('commented'), ('replied'), ('approved'), ('requested changes')) v,
         (VALUES ('github', 'GitHub'), ('forgejo', 'Forgejo')) f,
         (VALUES (':'), ('.')) p
), inline_prefix(pref) AS (
    VALUES (' commented on `'), (' replied in the thread on `')
), inline_raw AS (
    SELECT m.id, m.author, substr(m.rest, length(ip.pref) + 1) AS after_tick
    FROM mirrored m
    JOIN inline_prefix ip ON substr(m.rest, 1, length(ip.pref)) = ip.pref
), inline_after_path AS (
    SELECT id, author, substr(after_tick, instr(after_tick, '`') + 1) AS after_path
    FROM inline_raw
    WHERE instr(after_tick, '`') > 1
), inline_after_line AS (
    SELECT id, author,
        CASE
            WHEN after_path LIKE ' line %' AND instr(substr(after_path, 7), ' ') > 1
                 AND substr(after_path, 7, instr(substr(after_path, 7), ' ') - 1) GLOB '[0-9]*'
                 AND substr(after_path, 7, instr(substr(after_path, 7), ' ') - 1) NOT GLOB '*[^0-9]*'
            THEN substr(substr(after_path, 7), instr(substr(after_path, 7), ' '))
            ELSE after_path
        END AS after_line
    FROM inline_after_path
), inline_tail AS (
    SELECT id, author,
        CASE
            WHEN substr(after_line, 1, 20) = ' (before the change)'
            THEN substr(after_line, 21)
            ELSE after_line
        END AS tail
    FROM inline_after_line
), forge_tail(forge, tail) AS (
    SELECT f.column1, ' on ' || f.column2 || p.column1
    FROM (VALUES ('github', 'GitHub'), ('forgejo', 'Forgejo')) f,
         (VALUES (':'), ('.')) p
), named AS (
    SELECT m.id, m.author, sh.forge
    FROM mirrored m JOIN simple_head sh
      ON substr(m.rest, 1, length(sh.tail)) = sh.tail
     AND (length(m.rest) = length(sh.tail) OR substr(m.rest, length(sh.tail) + 1, 1) = ' ')
    UNION
    SELECT it.id, it.author, ft.forge
    FROM inline_tail it JOIN forge_tail ft
      ON substr(it.tail, 1, length(ft.tail)) = ft.tail
     AND (length(it.tail) = length(ft.tail) OR substr(it.tail, length(ft.tail) + 1, 1) = ' ')
)
UPDATE review_comments
SET relay_author = CASE WHEN review_comments.relay_author = '' THEN named.author ELSE review_comments.relay_author END,
    relayed_from = named.forge
FROM named
WHERE review_comments.id = named.id AND named.author != '';

UPDATE review_comments
SET relayed_from = coalesce(
    (SELECT e.relayed_from FROM pr_events e
     JOIN pull_requests p ON p.id = e.pr_id
     JOIN forges g ON g.id = p.forge_id AND g.mirror_account != ''
     WHERE e.pr_id = review_comments.pr_id
       AND lower(e.actor) = lower(g.mirror_account)
       AND e.relayed_from NOT IN ('', 'mirror')
       AND review_comments.kind = 'relayed' AND instr(review_comments.ext_id, '.') > 1
       AND e.ext_id = substr(review_comments.ext_id, 1, instr(review_comments.ext_id, '.') - 1)
     ORDER BY e.id DESC LIMIT 1),
    (SELECT e.relayed_from FROM pr_events e
     JOIN pull_requests p ON p.id = e.pr_id
     JOIN forges g ON g.id = p.forge_id AND g.mirror_account != ''
     WHERE e.pr_id = review_comments.pr_id
       AND lower(e.actor) = lower(g.mirror_account)
       AND lower(e.relay_author) = lower(review_comments.relay_author)
       AND e.relayed_from NOT IN ('', 'mirror')
     ORDER BY e.id DESC LIMIT 1),
    CASE WHEN review_comments.relay_id != '' THEN 'github' END,
    (SELECT CASE WHEN g.kind = 'github' THEN 'forgejo' ELSE 'github' END
     FROM pull_requests p JOIN forges g ON g.id = p.forge_id
     WHERE p.id = review_comments.pr_id)
)
WHERE kind != 'finding' AND finding_id IS NULL
  AND relay_author != '' AND relayed_from = ''
  AND EXISTS (
      SELECT 1 FROM pull_requests p
      JOIN forges g ON g.id = p.forge_id AND g.mirror_account != ''
      WHERE p.id = review_comments.pr_id
        AND lower(review_comments.author) = lower(g.mirror_account)
  );

-- Quarantine previously imported mirror-account PR review comments that were
-- not explicitly approved in outside_pr_text, are not from an allowlisted
-- trusted relayed review bot, and are not from a mapped Waypoint person on
-- their source forge. Following 0079_outside_pulls.sql, review_comments.body
-- is an excerpted/split copy and cannot produce a valid raw-text body_hash for
-- outside_pr_text; blanking and marking them gone hides them immediately, and
-- the next forge read (syncReviewComments) holds the exact raw forge text with
-- its true body_hash so person approval sticks.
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
      AND review_comments.relayed_from NOT IN ('', 'mirror')
      AND EXISTS (
          SELECT 1 FROM json_each(coalesce(
              (SELECT value FROM server_settings WHERE key = 'trusted_relayed_review_bots' AND trim(value) != '' AND json_valid(value) AND json_type(value) = 'array'),
              '["coderabbitai[bot]"]'
          )) WHERE lower(trim(value)) = lower(review_comments.relay_author)
      )
  )
  AND NOT (
      review_comments.relay_author != ''
      AND review_comments.relayed_from NOT IN ('', 'mirror')
      AND EXISTS (
          SELECT 1 FROM forge_people fp
          JOIN forges sg ON sg.id = fp.forge_id
          WHERE sg.kind = review_comments.relayed_from
            AND fp.login = review_comments.relay_author COLLATE NOCASE
            AND fp.user_id IS NOT NULL
            AND (sg.mirror_account = '' OR lower(sg.mirror_account) != lower(fp.login))
      )
  );

-- Recompute bot on surviving live mirror review comments so mapped human
-- reviewers (previously stored with bot=1 under a bot-named mirror) count as
-- people and allowlisted bots stay bot=1.
UPDATE review_comments
SET bot = CASE WHEN relay_author != '' AND relayed_from NOT IN ('', 'mirror') AND EXISTS (
    SELECT 1 FROM json_each(coalesce(
        (SELECT value FROM server_settings WHERE key = 'trusted_relayed_review_bots' AND trim(value) != '' AND json_valid(value) AND json_type(value) = 'array'),
        '["coderabbitai[bot]"]'
    )) WHERE lower(trim(value)) = lower(relay_author)
) THEN 1 ELSE 0 END
WHERE gone_at IS NULL AND kind != 'finding' AND finding_id IS NULL
  AND EXISTS (
      SELECT 1 FROM pull_requests p
      JOIN forges g ON g.id = p.forge_id AND g.mirror_account != ''
      WHERE p.id = review_comments.pr_id
        AND lower(review_comments.author) = lower(g.mirror_account)
  );
