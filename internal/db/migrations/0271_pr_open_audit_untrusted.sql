-- WP-2278: agent supersede trusts a pr.open audit row (Waypoint opened the pull
-- request for an agent) and distrusts pr.adopt (its agent name came from a ship
-- finding it already open, possibly a person's). Before this, recordOpened wrote
-- pr.open, with the same detail, for adopted pull requests too. A row Waypoint
-- wrote as it opened the pull request comes within moments of the forge's
-- created time (opened_at) and of Waypoint's first record of it (created_at);
-- an adopted one already existed. So only a row with no such pull request, no
-- forge created time, or either time more than two minutes from the row's is
-- relabelled pr.adopt, its detail saying what happened: those rows claimed an
-- open that wasn't Waypoint's. Rows Waypoint really opened keep pr.open.
UPDATE audit_log SET action = 'pr.adopt',
       detail = CASE WHEN detail LIKE 'opened %' THEN 'found already open: ' || substr(detail, 8) ELSE detail END
 WHERE action = 'pr.open' AND target_type = 'pr' AND about_agent != ''
   AND NOT EXISTS (SELECT 1 FROM pull_requests p WHERE p.id = audit_log.target_id
                   AND p.opened_at IS NOT NULL
                   AND abs(p.opened_at - audit_log.created_at) <= 120000
                   AND abs(p.created_at - audit_log.created_at) <= 120000);
