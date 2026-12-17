-- A babysit's rounds run on two CLIs (Claude Code, and Antigravity for the
-- assessor), and either's usage limit can hold while the other's rounds go on
-- (WP-2394). cli_limits keeps one per CLI:
-- {"claude":{"until":ms,"at":ms,"tries":n},…}, as limited_until, limited_at
-- and limited_tries did for the one there was. fault_until is the wait after a
-- round that ended in a fault, which shared limited_until (fault_tries > 0)
-- and so replaced a limit. The old columns are no longer read.
ALTER TABLE babysits ADD COLUMN cli_limits TEXT NOT NULL DEFAULT '{}';
ALTER TABLE babysits ADD COLUMN fault_until INTEGER NOT NULL DEFAULT 0;
UPDATE babysits SET fault_until = limited_until WHERE fault_tries > 0;
UPDATE babysits SET cli_limits = json_object('claude', json_object(
    'until', CASE WHEN fault_tries > 0 THEN 0 ELSE limited_until END,
    'at', CASE WHEN fault_tries > 0 THEN 0 ELSE limited_at END,
    'tries', limited_tries))
  WHERE limited_tries > 0 OR (limited_until > 0 AND fault_tries = 0);
