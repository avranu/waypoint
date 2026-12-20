-- The runner job (a babysit round) an agent recorded a review comment event
-- under, 0 for a person or a plain session. A running round that already
-- accepted or fixed a comment is not taken back when others settle the rest
-- (WP-2620).
ALTER TABLE review_comment_events ADD COLUMN runner_job_id INTEGER NOT NULL DEFAULT 0;
CREATE INDEX idx_review_comment_events_pr_job ON review_comment_events(pr_id, runner_job_id) WHERE runner_job_id != 0;
