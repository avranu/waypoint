-- Ask CodeRabbit to review draft pull requests once when opened (rather than
-- waiting for ready_for_review). Updates existing default rules added by
-- 0185_coderabbit_requests.sql without overwriting custom user edits.
UPDATE automations
SET rule = '{"trigger":{"event":"pr_updated","on":"new"},"pr":{"drafts":true,"skip_labels":["dependencies","autorelease: pending"],"skip_heads":["release-please--*"]},"actions":[{"type":"pr_comment","message":"@coderabbitai review"}]}',
    updated_at = CAST(strftime('%s','now') AS INTEGER) * 1000
WHERE name = 'Ask CodeRabbit to review'
  AND rule = '{"trigger":{"event":"pr_updated","on":"new"},"pr":{"skip_labels":["dependencies","autorelease: pending"],"skip_heads":["release-please--*"]},"actions":[{"type":"pr_comment","message":"@coderabbitai review"}]}';
