-- Separate releasing a safety screen from human review (WP-1361).
ALTER TABLE task_safety ADD COLUMN released_by INTEGER REFERENCES users(id) ON DELETE SET NULL;
ALTER TABLE task_safety ADD COLUMN released_at INTEGER;

-- Existing reviewed agent-filed issues and pages in goal_traces were recorded as
-- person_request ("Filed by a person"). Reclassify standalone ones immediately to
-- person_reviewed; RecomputeGoalTraces reconciles the rest of the graph.
UPDATE goal_traces
SET grounding = 'person_reviewed'
WHERE item_type = 'issue'
  AND grounding = 'person_request'
  AND EXISTS (
      SELECT 1 FROM issues i
      WHERE i.id = goal_traces.item_id
        AND i.reporter_agent != ''
        AND i.parent_id IS NULL
  )
  AND NOT EXISTS (
      SELECT 1 FROM knowledge_links kl
      WHERE kl.src_type = 'issue' AND kl.src_id = goal_traces.item_id AND kl.rel IN ('serves', 'implements')
  )
  AND NOT EXISTS (
      SELECT 1 FROM goal_drift_flag_issues fi
      JOIN goal_drift_flags f ON f.id = fi.flag_id
      WHERE fi.issue_id = goal_traces.item_id AND f.answer = 'intent'
  );

UPDATE goal_traces
SET grounding = 'person_reviewed'
WHERE item_type = 'page'
  AND grounding = 'person_request'
  AND EXISTS (
      SELECT 1 FROM pages p
      WHERE p.id = goal_traces.item_id
        AND p.created_agent != ''
  )
  AND NOT EXISTS (
      SELECT 1 FROM page_issues pi WHERE pi.page_id = goal_traces.item_id
  )
  AND NOT EXISTS (
      SELECT 1 FROM knowledge_links kl
      WHERE kl.src_type = 'page' AND kl.src_id = goal_traces.item_id AND kl.rel IN ('serves', 'implements')
  );

-- A finished task's snapshot may hang from person-written work through any
-- edge of the graph, which only RecomputeGoalTraces walks. Mark the snapshots
-- of agent-filed done tasks stale: reads fall back to goal_traces, and the next
-- recompute takes them again.
UPDATE goal_finished
SET resolved_at = 0
WHERE grounding = 'person_request'
  AND EXISTS (
      SELECT 1 FROM issues i
      JOIN statuses st ON st.id = i.status_id
      JOIN goal_traces gt ON gt.item_type = 'issue' AND gt.item_id = i.id
      WHERE i.id = goal_finished.issue_id
        AND i.reporter_agent != ''
        AND st.category = 'done'
        AND i.resolved_at = goal_finished.resolved_at
  );
