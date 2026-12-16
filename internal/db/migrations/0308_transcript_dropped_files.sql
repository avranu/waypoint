-- The files behind a machine's transcript drop counts (WP-2397): JSON list of
-- {reason, path, session, size, off, at}, the newest the client keeps (a
-- bounded list), so "22 deleted_unsent" can be traced to what was lost.
ALTER TABLE usage_machines ADD COLUMN transcript_dropped_files TEXT NOT NULL DEFAULT '[]';
