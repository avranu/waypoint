-- WP-2499: asynchronous adversarial review results for pending human requests.
CREATE TABLE request_reviews (
    request_id            INTEGER PRIMARY KEY REFERENCES requests(id) ON DELETE CASCADE,
    status                TEXT NOT NULL,            -- pending, running, done, skipped, error
    verdict               TEXT NOT NULL DEFAULT '', -- appropriate, concerns, misdirected
    summary               TEXT NOT NULL DEFAULT '',
    findings              TEXT NOT NULL DEFAULT '[]',
    suggested_alternative TEXT NOT NULL DEFAULT '',
    model                 TEXT NOT NULL DEFAULT '',
    same_family           INTEGER NOT NULL DEFAULT 0,
    truncated             INTEGER NOT NULL DEFAULT 0,
    error                 TEXT NOT NULL DEFAULT '',
    attempts              INTEGER NOT NULL DEFAULT 0,
    created_at            INTEGER NOT NULL,
    started_at            INTEGER,
    finished_at           INTEGER,
    updated_at            INTEGER NOT NULL
);

CREATE INDEX request_reviews_status_idx ON request_reviews(status, updated_at);
