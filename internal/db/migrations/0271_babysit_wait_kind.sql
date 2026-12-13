-- WP-2238: structured wait_kind and once-per-event wake_event tracking on
-- babysits so transient non-person waits (runner, audit, cooldown) wake
-- deterministically on matching events while human, parked, protected, and
-- review-gate waits are never auto-woken (WP-ADR138, WP-ADR169).
ALTER TABLE babysits ADD COLUMN wait_kind TEXT NOT NULL DEFAULT '';
ALTER TABLE babysits ADD COLUMN wake_event TEXT NOT NULL DEFAULT '';

-- Backfill wait_kind for active babysits using conservative precedence so
-- non-wakeable waits (park, protected, review_gate, person) always win over
-- transient kinds.
UPDATE babysits
   SET wait_kind = CASE
       WHEN state IN ('working', 'ready', 'merged', 'stopped', 'gave_up') THEN ''
       WHEN state = 'resting'
            OR wait LIKE 'waiting for a person''s answer: %'
            OR wait LIKE 'resting out of the merge line: %' THEN 'park'
       WHEN wait LIKE '%protected files%' THEN 'protected'
       WHEN wait LIKE 'review gate: %' THEN 'review_gate'
       WHEN wait LIKE '% asked for changes'
            OR wait LIKE '% for a person: %'
            OR wait LIKE 'waiting for a person%'
            OR wait LIKE 'from outside;%'
            OR wait LIKE 'no CI run started on %'
            OR wait LIKE 'couldn''t merge: %'
            OR wait LIKE 'a person said to stop this: it %'
            OR wait LIKE 'stacked on a pull request closed without merging%'
            OR wait = 'still a draft' THEN 'person'
       WHEN wait = 'verifying follow-up audit failed; retrying after cooldown'
            OR wait LIKE 'its follow-up audit %; Waypoint retries it %'
            OR wait LIKE '%usage limit stopped the last round%'
            OR wait LIKE 'the last round didn''t start, so it isn''t counted%' THEN 'cooldown'
       WHEN wait LIKE 'audit #%'
            OR wait LIKE 'waiting for audit #%'
            OR wait = 'waiting for verifying follow-up audit to finish'
            OR wait LIKE 'footprint check #%' THEN 'audit'
       WHEN wait LIKE 'waiting for a runner of %'
            OR wait LIKE 'waiting to retry the runner check: %'
            OR (state = 'needs_person' AND (
                wait LIKE '%no runner of %'
                OR wait LIKE '%no online runner of %'
                OR wait LIKE '%no runner available%'
                OR wait LIKE '%to check who wrote it%'
            )) THEN 'runner'
       ELSE ''
   END
 WHERE ended_at IS NULL AND wait != '';

CREATE INDEX IF NOT EXISTS idx_babysits_active_wait_kind
    ON babysits(wait_kind, owner_id)
 WHERE ended_at IS NULL AND wait_kind != '';
