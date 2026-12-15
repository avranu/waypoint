-- Record which CLI hit a babysit usage limit so Claude and Antigravity limits
-- do not block each other or cross-check the wrong quota pool (WP-2394).
ALTER TABLE babysits ADD COLUMN limited_cli TEXT NOT NULL DEFAULT '';
