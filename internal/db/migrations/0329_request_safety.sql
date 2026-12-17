-- Advisory safety classification for human requests (WP-2498).
-- Never gates filing or human decisions; surfaces risk flags and a concise
-- explanation before a person approves, applies, or runs a request.
CREATE TABLE request_safety (
    request_id INTEGER PRIMARY KEY REFERENCES requests(id) ON DELETE CASCADE,
    content_hash TEXT NOT NULL,
    verdict TEXT NOT NULL,
    flags TEXT NOT NULL DEFAULT '[]',
    rules TEXT NOT NULL DEFAULT '[]',
    reason TEXT NOT NULL DEFAULT '',
    model TEXT NOT NULL DEFAULT '',
    error TEXT NOT NULL DEFAULT '',
    attempts INTEGER NOT NULL DEFAULT 0,
    truncated INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);

CREATE INDEX idx_request_safety_verdict_updated ON request_safety(verdict, updated_at);
