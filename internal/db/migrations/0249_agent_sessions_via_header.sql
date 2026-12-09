-- Marks agent_sessions rows that EnsureCLISession created from an
-- X-Waypoint-Session header rather than a hook (WP-2242). The daily bound on
-- header-registered non-Claude sessions counts only these, so hook traffic
-- from real Antigravity/T3 sessions can't lock out wp ship's registration.
ALTER TABLE agent_sessions ADD COLUMN via_header INTEGER NOT NULL DEFAULT 0;
