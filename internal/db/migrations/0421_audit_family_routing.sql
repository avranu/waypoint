-- Persist OpenLLMs family-exclusion list and paid-routing mode on code_audits
-- so off-Claude quota fallback and parallel cross-family companion audits
-- delegate family/quota routing cleanly to OpenLLMs across retries and restarts
-- (WP-3004).

ALTER TABLE code_audits ADD COLUMN exclude_families TEXT NOT NULL DEFAULT '[]';
ALTER TABLE code_audits ADD COLUMN gateway_paid TEXT NOT NULL DEFAULT '';
