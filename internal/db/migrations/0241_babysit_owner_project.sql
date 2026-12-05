-- WP-2190: the project whose membership a babysit's runner owner must keep
-- when Waypoint, not the owner, put its rounds on their runners: the
-- project of the automation that started it, or for an armed merge, a rule
-- with no project or a project's fallback owner, the first of the pull
-- request's projects the owner is a member of (else its first). Carried over
-- when it is resumed. 0: the owner started it on their own runner.
ALTER TABLE babysits ADD COLUMN owner_project_id INTEGER NOT NULL DEFAULT 0;

-- Babysits from before: those an automation or arming started (or a resume
-- of one) are held to the pull request's project as a new one would be. The
-- rule's own project wasn't recorded, so it is the owner's project of the
-- repository's, which a saver removed from every one of them doesn't have.
UPDATE babysits AS b
   SET owner_project_id = coalesce((
         SELECT r.project_id FROM project_repos r JOIN pull_requests p ON p.forge_id = r.forge_id AND p.repo = r.repo COLLATE NOCASE
          WHERE p.id = b.pr_id
          ORDER BY EXISTS (SELECT 1 FROM project_members m WHERE m.project_id = r.project_id AND m.user_id = b.owner_id) DESC, r.project_id
          LIMIT 1), 0)
 WHERE b.owner_id IS NOT NULL AND b.owner_id != 0
   AND (b.started_via = 'automation'
        OR (b.started_via = 'resume' AND (
              SELECT o.started_via FROM babysits o
               WHERE o.pr_id = b.pr_id AND o.id < b.id AND o.started_via != 'resume'
               ORDER BY o.id DESC LIMIT 1) = 'automation'));
