-- Record structured needs_person trigger metadata on active babysits and
-- transition history so recurring automation gaps can be surfaced in
-- wp server problems and periodic health review telemetry (WP-2734).
ALTER TABLE babysits ADD COLUMN needs_person_reason_kind TEXT NOT NULL DEFAULT '';
ALTER TABLE babysits ADD COLUMN needs_person_trigger_site TEXT NOT NULL DEFAULT '';

ALTER TABLE babysit_waits ADD COLUMN reason_kind TEXT NOT NULL DEFAULT '';
ALTER TABLE babysit_waits ADD COLUMN trigger_site TEXT NOT NULL DEFAULT '';

CREATE INDEX idx_babysit_waits_needs_person_recent
    ON babysit_waits(state, at DESC, reason_kind, trigger_site)
    WHERE state = 'needs_person';

CREATE INDEX idx_babysit_waits_babysit_at
    ON babysit_waits(babysit_id, at DESC, id DESC);
