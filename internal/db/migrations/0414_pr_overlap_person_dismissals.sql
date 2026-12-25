-- A dismissed pair with action keep_separate is now one an agent cleared, which
-- later pushes can reopen (WP-2770). Until now only people dismissed pairs, and
-- some of those rows still carry the action of an earlier decision.
UPDATE pr_overlaps SET action = '' WHERE status = 'dismissed' AND action != '';
