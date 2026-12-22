-- Claude Opus 5.6 and Sonnet 5.6, at the 5.5 rates. The time this runs is also
-- when the short names "opus" and "sonnet" in new records start to mean 5.6
-- (internal/core/model_aliases.go).
INSERT OR IGNORE INTO model_prices(model, input, output, cache_write_5m, cache_write_1h, cache_read, updated_at) VALUES
    ('claude-opus-5-6', 4, 20, 5, 8, 0.2, 0),
    ('claude-sonnet-5-6', 2, 10, 2.5, 4, 0.1, 0);
