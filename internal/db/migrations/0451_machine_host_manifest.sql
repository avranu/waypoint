-- Store auto-generated, sanitized host-capability manifest per machine
-- (WP-3105 / WP-ADR44 / SYSA-ADR1).
ALTER TABLE machine_reports ADD COLUMN host_manifest TEXT NOT NULL DEFAULT '';
