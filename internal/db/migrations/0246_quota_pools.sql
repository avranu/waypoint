-- Add a provider/pool dimension to quota_samples so Claude Code and
-- Antigravity (Gemini / Claude & GPT) quota pools are tracked independently
-- without mixing samples into Claude Code's Quota Guard (WP-2241).
ALTER TABLE quota_samples ADD COLUMN pool TEXT NOT NULL DEFAULT 'claude';
CREATE INDEX quota_samples_pool_time ON quota_samples(user_id, pool, span, at);
