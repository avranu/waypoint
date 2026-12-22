-- Backfill AuditAttempt.Outage on pre-WP-2457 failed PR audits (WP-2643).
--
-- WP-2457 (v0.195.0) began recording structured AuditAttempt.Outage at the
-- point each attempt fails so verifyAuditOutage reads only the structured flag
-- and never parses Error strings at runtime. Failed verifying audits recorded
-- before an instance upgraded to v0.195.0 lack the outage key and stayed
-- permanently exhausted. Backfill them once at upgrade time instead of
-- maintaining runtime string heuristics or a hard-coded deploy timestamp.
UPDATE code_audits
SET attempts = (
    SELECT json_group_array(
        CASE
            WHEN json_type(je.value) = 'object' AND (
                json_extract(je.value, '$.outcome') IN ('busy', 'spent')
                OR (
                    json_extract(je.value, '$.outcome') = 'stopped'
                    AND json_extract(je.value, '$.error') = 'The runner was stopped.'
                )
                OR (
                    json_extract(je.value, '$.outcome') = 'skipped'
                    AND json_extract(je.value, '$.error') LIKE '% hit a usage limit recently; skipping to the next model'
                )
                OR (
                    json_extract(je.value, '$.outcome') = 'unavailable'
                    AND (
                        json_extract(je.value, '$.error') LIKE 'no runner with % is online'
                        OR json_extract(je.value, '$.error') LIKE 'no runner took it in %'
                        OR json_extract(je.value, '$.error') IN (
                            'no runner can take it',
                            'no runner took it within a day',
                            'the runner that took it went silent and never reported back'
                        )
                    )
                )
                OR (
                    json_extract(je.value, '$.outcome') = 'model'
                    AND json_extract(je.value, '$.model') LIKE 'gateway/%'
                    AND (
                        EXISTS (
                            SELECT 1 FROM runner_jobs j
                            WHERE j.id = json_extract(je.value, '$.job')
                              AND json_valid(j.result)
                              AND json_extract(j.result, '$.gateway_error') = 'server'
                        )
                        OR (
                            (
                                coalesce(json_extract(je.value, '$.job'), 0) = 0
                                OR NOT EXISTS (
                                    SELECT 1 FROM runner_jobs j
                                    WHERE j.id = json_extract(je.value, '$.job')
                                )
                            )
                            AND json_extract(je.value, '$.error') LIKE 'The audit through the gateway failed (server):%'
                        )
                    )
                )
            )
            THEN json(json_set(je.value, '$.outage', json('true')))
            ELSE json(je.value)
        END
        ORDER BY CAST(je.key AS INTEGER)
    )
    FROM json_each(code_audits.attempts) je
)
WHERE status = 'failed'
  AND purpose = ''
  AND pr_id IS NOT NULL
  AND json_valid(attempts)
  AND json_type(attempts) = 'array'
  AND NOT EXISTS (
      SELECT 1 FROM json_each(code_audits.attempts) je
      WHERE json_type(je.value) = 'object'
        AND json_extract(je.value, '$.outage') = 1
  )
  AND EXISTS (
      SELECT 1 FROM json_each(code_audits.attempts) je
      WHERE json_type(je.value) = 'object' AND (
          json_extract(je.value, '$.outcome') IN ('busy', 'spent')
          OR (
              json_extract(je.value, '$.outcome') = 'stopped'
              AND json_extract(je.value, '$.error') = 'The runner was stopped.'
          )
          OR (
              json_extract(je.value, '$.outcome') = 'skipped'
              AND json_extract(je.value, '$.error') LIKE '% hit a usage limit recently; skipping to the next model'
          )
          OR (
              json_extract(je.value, '$.outcome') = 'unavailable'
              AND (
                  json_extract(je.value, '$.error') LIKE 'no runner with % is online'
                  OR json_extract(je.value, '$.error') LIKE 'no runner took it in %'
                  OR json_extract(je.value, '$.error') IN (
                      'no runner can take it',
                      'no runner took it within a day',
                      'the runner that took it went silent and never reported back'
                  )
              )
          )
          OR (
              json_extract(je.value, '$.outcome') = 'model'
              AND json_extract(je.value, '$.model') LIKE 'gateway/%'
              AND (
                  EXISTS (
                      SELECT 1 FROM runner_jobs j
                      WHERE j.id = json_extract(je.value, '$.job')
                        AND json_valid(j.result)
                        AND json_extract(j.result, '$.gateway_error') = 'server'
                  )
                  OR (
                      (
                          coalesce(json_extract(je.value, '$.job'), 0) = 0
                          OR NOT EXISTS (
                              SELECT 1 FROM runner_jobs j
                              WHERE j.id = json_extract(je.value, '$.job')
                          )
                      )
                      AND json_extract(je.value, '$.error') LIKE 'The audit through the gateway failed (server):%'
                  )
              )
          )
      )
  );
