-- Separate releasing a safety screen from human review (WP-1361).
ALTER TABLE task_safety ADD COLUMN released_by INTEGER REFERENCES users(id) ON DELETE SET NULL;
ALTER TABLE task_safety ADD COLUMN released_at INTEGER;

-- Existing reviewed agent-filed issues (including subtasks whose ancestor chain
-- is entirely agent-filed) and pages in goal_traces/goal_finished were recorded
-- as person_request ("Filed by a person"). Reclassify them to person_reviewed;
-- RecomputeGoalTraces reconciles any remaining live graph edges in goal_traces.
WITH RECURSIVE up(orig_id, id, reporter_agent, outside, text_agent, reviewed_at, parent_id, depth) AS (
    SELECT id, id, reporter_agent, outside, text_agent, reviewed_at, parent_id, 0 FROM issues WHERE reporter_agent != ''
    UNION ALL
    SELECT up.orig_id, p.id, p.reporter_agent, p.outside, p.text_agent, p.reviewed_at, p.parent_id, up.depth + 1
    FROM up JOIN issues p ON p.id = up.parent_id
    WHERE up.depth < 32
)
UPDATE goal_traces
SET grounding = 'person_reviewed'
WHERE item_type = 'issue'
  AND grounding = 'person_request'
  AND EXISTS (SELECT 1 FROM issues i WHERE i.id = goal_traces.item_id AND i.reporter_agent != '')
  AND EXISTS (
      SELECT 1 FROM up
      WHERE up.orig_id = goal_traces.item_id
        AND up.outside = 0
        AND (up.text_agent = '' OR up.reviewed_at IS NOT NULL)
  )
  AND NOT EXISTS (SELECT 1 FROM up WHERE up.orig_id = goal_traces.item_id AND up.reporter_agent = '')
  AND NOT EXISTS (
      SELECT 1 FROM knowledge_links kl
      WHERE kl.src_type = 'issue'
        AND kl.src_id IN (SELECT up.id FROM up WHERE up.orig_id = goal_traces.item_id)
        AND kl.rel IN ('serves', 'implements')
  )
  AND NOT EXISTS (
      SELECT 1 FROM goal_drift_flag_issues fi
      JOIN goal_drift_flags f ON f.id = fi.flag_id
      WHERE fi.issue_id IN (SELECT up.id FROM up WHERE up.orig_id = goal_traces.item_id)
        AND f.answer = 'intent'
  );

UPDATE goal_traces
SET grounding = 'person_reviewed'
WHERE item_type = 'page'
  AND grounding = 'person_request'
  AND EXISTS (
      SELECT 1 FROM pages p
      WHERE p.id = goal_traces.item_id
        AND p.created_agent != ''
        AND (p.text_agent = '' OR p.reviewed_at IS NOT NULL)
  )
  AND NOT EXISTS (
      SELECT 1 FROM page_issues pi WHERE pi.page_id = goal_traces.item_id
  )
  AND NOT EXISTS (
      SELECT 1 FROM knowledge_links kl
      WHERE kl.src_type = 'page' AND kl.src_id = goal_traces.item_id AND kl.rel IN ('serves', 'implements')
  );

WITH RECURSIVE up(orig_id, id, reporter_agent, outside, text_agent, reviewed_at, parent_id, depth) AS (
    SELECT id, id, reporter_agent, outside, text_agent, reviewed_at, parent_id, 0 FROM issues WHERE reporter_agent != ''
    UNION ALL
    SELECT up.orig_id, p.id, p.reporter_agent, p.outside, p.text_agent, p.reviewed_at, p.parent_id, up.depth + 1
    FROM up JOIN issues p ON p.id = up.parent_id
    WHERE up.depth < 32
)
UPDATE goal_finished
SET grounding = 'person_reviewed'
WHERE grounding = 'person_request'
  AND EXISTS (SELECT 1 FROM issues i WHERE i.id = goal_finished.issue_id AND i.reporter_agent != '')
  AND EXISTS (
      SELECT 1 FROM up
      WHERE up.orig_id = goal_finished.issue_id
        AND up.outside = 0
        AND (up.text_agent = '' OR up.reviewed_at IS NOT NULL)
  )
  AND NOT EXISTS (SELECT 1 FROM up WHERE up.orig_id = goal_finished.issue_id AND up.reporter_agent = '')
  AND NOT EXISTS (
      SELECT 1 FROM knowledge_links kl
      WHERE kl.src_type = 'issue'
        AND kl.src_id IN (SELECT up.id FROM up WHERE up.orig_id = goal_finished.issue_id)
        AND kl.rel IN ('serves', 'implements')
  )
  AND NOT EXISTS (
      SELECT 1 FROM goal_drift_flag_issues fi
      JOIN goal_drift_flags f ON f.id = fi.flag_id
      WHERE fi.issue_id IN (SELECT up.id FROM up WHERE up.orig_id = goal_finished.issue_id)
        AND f.answer = 'intent'
  );
