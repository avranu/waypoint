-- Record the source forge kind for mirror-relayed outside items and comments
-- so mapping a native login on a mirror forge never auto-releases held text
-- relayed from another forge (WP-2705).
ALTER TABLE issues ADD COLUMN outside_relayed_from TEXT NOT NULL DEFAULT '';
ALTER TABLE outside_text ADD COLUMN relayed_from TEXT NOT NULL DEFAULT '';
ALTER TABLE outside_pr_text ADD COLUMN relayed_from TEXT NOT NULL DEFAULT '';
