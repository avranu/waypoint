-- Record which harness's delegation instructions were rendered for each drawn
-- task so estimates can adjust for harness differences and audit history shows
-- which variant was served (WP-2260).
ALTER TABLE delegation_assignments ADD COLUMN harness TEXT NOT NULL DEFAULT '';
