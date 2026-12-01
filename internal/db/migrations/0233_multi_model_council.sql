-- WP-2067: Multi-model adversarial council: cross-audit finding links,
-- per-family gateway targeting & refusal isolation, origin attribution for
-- OpenLLMs /feedback accuracy, and idempotent council settlement.

CREATE TABLE code_audit_finding_links (
	canonical_finding_id INTEGER NOT NULL REFERENCES code_audit_findings(id) ON DELETE CASCADE,
	sibling_finding_id   INTEGER NOT NULL REFERENCES code_audit_findings(id) ON DELETE CASCADE,
	canonical_audit_id   INTEGER NOT NULL REFERENCES code_audits(id) ON DELETE CASCADE,
	sibling_audit_id     INTEGER NOT NULL REFERENCES code_audits(id) ON DELETE CASCADE,
	family               TEXT NOT NULL DEFAULT '',
	created_at           INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (canonical_finding_id, sibling_finding_id),
	CHECK (canonical_finding_id != sibling_finding_id),
	CHECK (canonical_audit_id != sibling_audit_id)
);

CREATE INDEX idx_cafl_sibling ON code_audit_finding_links(sibling_finding_id);
CREATE INDEX idx_cafl_canon_audit ON code_audit_finding_links(canonical_audit_id);
CREATE INDEX idx_cafl_sib_audit ON code_audit_finding_links(sibling_audit_id);

ALTER TABLE code_audits ADD COLUMN target_family TEXT NOT NULL DEFAULT '';
ALTER TABLE code_audits ADD COLUMN no_openllms_feedback INTEGER NOT NULL DEFAULT 0;

ALTER TABLE code_audit_findings ADD COLUMN origin_audit_id INTEGER REFERENCES code_audits(id) ON DELETE SET NULL;

ALTER TABLE work_log ADD COLUMN council_settled_at INTEGER;

ALTER TABLE gateway_tasks ADD COLUMN report_feedback INTEGER NOT NULL DEFAULT 1;
