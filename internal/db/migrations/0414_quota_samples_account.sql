-- Track the provider OAuth account key on quota_samples so concurrent accounts
-- under one user (e.g. a second account with a later resets_at) do not shadow
-- a 100%-exhausted account (WP-2683).
ALTER TABLE quota_samples ADD COLUMN account TEXT NOT NULL DEFAULT '';
CREATE INDEX quota_samples_pool_account_time ON quota_samples(user_id, pool, account, span, at);
