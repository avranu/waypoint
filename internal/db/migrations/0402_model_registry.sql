-- WP-2677: Self-adapting model registry, alias timeline, and auto-synced prices.
-- Lets Waypoint discover new models and versions from runners (T3 manifest,
-- CLI probes), OpenLLMs /v1/models, and observed sessions/jobs, and price/offer/
-- resolve them the same day with no code changes or per-release migrations.

ALTER TABLE model_prices ADD COLUMN source TEXT NOT NULL DEFAULT '';

-- Models whose price an admin deleted: no automatic sync puts one back.
CREATE TABLE model_price_deletions (
    model      TEXT PRIMARY KEY,
    deleted_at INTEGER NOT NULL
);

CREATE TABLE discovered_models (
    surface       TEXT NOT NULL, -- 't3', 'cli', 'gateway'
    provider      TEXT NOT NULL, -- e.g. 'claudeAgent', 'antigravity', 'codex', 'claude', 'cursor', 'gateway'
    model_id      TEXT NOT NULL, -- concrete model id, e.g. 'claude-opus-5-6', 'gemini-helium'
    label         TEXT NOT NULL DEFAULT '',
    is_default    INTEGER NOT NULL DEFAULT 0,
    free          INTEGER NOT NULL DEFAULT 0,
    context_len   INTEGER NOT NULL DEFAULT 0,
    runner_id     INTEGER NOT NULL DEFAULT 0, -- 0 for gateway/global; runner id for runner-scoped discovery
    first_seen_at INTEGER NOT NULL,
    last_seen_at  INTEGER NOT NULL,
    PRIMARY KEY (surface, provider, model_id, runner_id)
);
CREATE INDEX idx_discovered_models_seen ON discovered_models(surface, provider, last_seen_at);
CREATE INDEX idx_discovered_models_runner ON discovered_models(runner_id) WHERE runner_id > 0;

CREATE TABLE model_alias_history (
    alias         TEXT NOT NULL, -- family alias: 'opus', 'sonnet', 'haiku', 'fable', 'mythos', ...
    model         TEXT NOT NULL, -- concrete versioned id: 'claude-opus-5-5', 'claude-opus-5-6', ...
    first_seen_at INTEGER NOT NULL, -- 0 for pre-tracking baseline
    last_seen_at  INTEGER NOT NULL,
    source        TEXT NOT NULL DEFAULT '', -- 'seed', 't3', 'cli', 'session', 'usage', 'job', 'gateway'
    PRIMARY KEY (alias, model)
);
CREATE INDEX idx_model_alias_history_alias ON model_alias_history(alias, first_seen_at);

-- Historical pre-tracking baseline so records created before a newer model
-- version was first observed keep resolving bare aliases to what they meant
-- at the time.
INSERT OR IGNORE INTO model_alias_history(alias, model, first_seen_at, last_seen_at, source) VALUES
    ('opus', 'claude-opus-5-5', 0, 0, 'seed'),
    ('sonnet', 'claude-sonnet-5-5', 0, 0, 'seed'),
    ('haiku', 'claude-haiku-5-5', 0, 0, 'seed'),
    ('fable', 'claude-fable-5-2', 0, 0, 'seed'),
    ('mythos', 'claude-mythos-5-2', 0, 0, 'seed'),
    ('neon', 'gemini-4-neon', 0, 0, 'seed'),
    ('hydrogen', 'gemini-4-hydrogen', 0, 0, 'seed'),
    ('carbon', 'gemini-4-carbon', 0, 0, 'seed'),
    ('argon', 'gemini-4-argon', 0, 0, 'seed'),
    ('orchestrator', 'gemini-pro-orchestrator', 0, 0, 'seed');
