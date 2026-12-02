-- Record when a cancelled audit was replaced by a requeued audit (WP-2155).
-- Requeued cancellations neither satisfy headAudited nor shadow earlier/later
-- audits in newestOf, while plain cancellations keep their fail-open waive
-- semantics.
ALTER TABLE code_audits ADD COLUMN requeued_as INTEGER;
