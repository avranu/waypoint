-- Partial index for measuredCompactKeeps (WP-1183, audit 3042.26): reads
-- recent manual compactions with post_tokens > 0 per user without scanning
-- fact_compactions.
CREATE INDEX IF NOT EXISTS fact_compactions_user_trigger_at
    ON fact_compactions(user_id, trigger, at)
    WHERE post_tokens > 0;
