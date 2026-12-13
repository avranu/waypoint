-- Record the harness of the agent each delegation trial arm was drawn for, so
-- each harness's outcomes are fitted apart and its arm text is told in its own
-- tools (WP-2260). Rows drawn before this column existed keep '' and stay in
-- Claude Code's estimate, as they were before: their harness is not guessed
-- after the fact.
ALTER TABLE delegation_assignments ADD COLUMN harness TEXT NOT NULL DEFAULT '';
