-- WP-2392: a babysit's safety cap is 25 rounds. Running babysits take it too.
UPDATE babysits SET max_rounds = 25 WHERE ended_at IS NULL AND max_rounds < 25;
