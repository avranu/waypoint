-- Seed Claude Fable 5.2 / Mythos 5.2 list prices and correct seeded
-- Claude Sonnet 5.5 cache_read price (0.1 vs 0.2 USD/MTok), verified
-- empirically against Claude Code cost-state records (WP-2454).
-- Preserve any admin-edited rows (updated_at > 0 or updated_by IS NOT NULL).
INSERT OR IGNORE INTO model_prices(model, input, output, cache_write_5m, cache_write_1h, cache_read, updated_at) VALUES
    ('claude-fable-5-2',  8, 40, 10, 16, 0.2, 0),
    ('claude-mythos-5-2', 8, 40, 10, 16, 0.2, 0);

UPDATE model_prices
SET cache_read = 0.1
WHERE model = 'claude-sonnet-5-5'
  AND updated_at = 0
  AND updated_by IS NULL
  AND cache_read = 0.2;
