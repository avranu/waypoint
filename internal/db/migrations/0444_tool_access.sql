-- Which models may use which tools (WP-2808): what each person changed from
-- Waypoint's defaults. No row: all defaults.
CREATE TABLE tool_access_settings (
    user_id    INTEGER PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    settings   TEXT    NOT NULL DEFAULT '{}', -- toolaccess.Settings
    updated_at INTEGER NOT NULL
);
