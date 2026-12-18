-- Knowledge links cleanup for requests and agent instructions, issue-scoped
-- request index, and precedent/dedup deflection telemetry (WP-2515).

CREATE TRIGGER knowledge_links_request AFTER DELETE ON requests BEGIN
    DELETE FROM knowledge_links WHERE (src_type = 'request' AND src_id = old.id) OR (dst_type = 'request' AND dst_id = old.id);
END;

CREATE TRIGGER knowledge_links_instruction AFTER DELETE ON agent_instructions BEGIN
    DELETE FROM knowledge_links WHERE (src_type = 'instruction' AND src_id = old.id) OR (dst_type = 'instruction' AND dst_id = old.id);
END;

CREATE INDEX IF NOT EXISTS requests_issue_state ON requests(issue_id, state) WHERE issue_id IS NOT NULL;

CREATE TABLE request_precedent_events (
    id               INTEGER PRIMARY KEY,
    project_id       INTEGER REFERENCES projects(id) ON DELETE CASCADE,
    issue_id         INTEGER REFERENCES issues(id) ON DELETE SET NULL,
    request_id       INTEGER REFERENCES requests(id) ON DELETE CASCADE,
    user_id          INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    kind             TEXT    NOT NULL, -- 'open_dedup', 'precedent_hit', 'promoted'
    matched_kind     TEXT    NOT NULL DEFAULT '', -- 'open_request', 'answered_request', 'decision', 'glossary', 'instruction'
    matched_ref      TEXT    NOT NULL DEFAULT '',
    agent            TEXT    NOT NULL DEFAULT '',
    created_at       INTEGER NOT NULL,
    session_id       INTEGER REFERENCES agent_sessions(id) ON DELETE SET NULL,
    session_issue_id INTEGER REFERENCES issues(id) ON DELETE SET NULL
);

CREATE INDEX request_precedent_events_created ON request_precedent_events(created_at, project_id);
CREATE INDEX request_precedent_events_promoted ON request_precedent_events(kind, request_id, created_at);
