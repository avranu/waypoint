-- Persist per-head live-session deferral start on babysits so that once
-- liveSessionDeferMax expires and a replacement round is queued (moving state
-- to working), runner claim and babysitStep remember the expired deferral for
-- that head instead of withdrawing and re-deferring in an infinite loop (WP-2458).
ALTER TABLE babysits ADD COLUMN live_defer_sha TEXT NOT NULL DEFAULT '';
ALTER TABLE babysits ADD COLUMN live_defer_at INTEGER NOT NULL DEFAULT 0;

-- The runner job whose CLI last posted this session's hooks; NULL for a
-- session a person runs. A babysit round's own session, left "working" when
-- the round was killed, must not defer the next round.
ALTER TABLE agent_sessions ADD COLUMN runner_job INTEGER;
