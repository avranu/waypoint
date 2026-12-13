-- WP-2278: agent supersede trusts a pr.open audit row (Waypoint opened the pull
-- request for an agent) and distrusts pr.adopt (its agent name came from a ship
-- finding it already open, possibly a person's). Before this, recordOpened wrote
-- pr.open for adopted pull requests too and nothing tells those rows apart, so
-- every earlier row is reclassified as pr.adopt: it fails closed, and a pull
-- request an agent opened still qualifies by its description or forge account.
UPDATE audit_log SET action = 'pr.adopt'
 WHERE action = 'pr.open' AND target_type = 'pr' AND about_agent != '';
