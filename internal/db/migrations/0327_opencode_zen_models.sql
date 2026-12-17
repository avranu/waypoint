-- Saved choices that send a coding agent to OpenCode Zen go through OpenLLMs
-- instead (WP-2473): the opencode CLI refuses Zen's models from here on, so a
-- rule or setting that names one would fail every run until someone edited it.
--
-- Zen's models are opencode/<model>, or a bare name with no provider. Only a
-- model's own value is rewritten, found by its place in the JSON: a prompt that
-- mentions one is someone's text, and {provider_id, model} is an AI provider
-- the server calls, not the CLI. What already ran (automation_rules, code_audits,
-- runner_jobs) keeps the name it ran with.

-- Automation rules: {"cli": "opencode", "model": M}, wherever a step keeps a chain.
UPDATE automations SET rule = (
    WITH RECURSIVE
        hit(n, path) AS (
            SELECT row_number() OVER (ORDER BY j.id), j.fullkey FROM json_tree(automations.rule) j
            WHERE j.type = 'text' AND j.key = 'model'
        AND trim(json_extract(automations.rule, j.path || '.cli')) = 'opencode'
        AND (trim(j.atom) LIKE 'opencode/%' OR (trim(j.atom) != '' AND trim(j.atom) NOT LIKE '%/%'))),
        fold(n, doc) AS (
            SELECT 0, automations.rule
            UNION ALL
            SELECT hit.n, json_set(fold.doc, hit.path, 'openllms/free') FROM fold JOIN hit ON hit.n = fold.n + 1)
    SELECT doc FROM fold ORDER BY n DESC LIMIT 1)
WHERE CASE WHEN json_valid(automations.rule) THEN EXISTS (
    SELECT 1 FROM json_tree(automations.rule) j
    WHERE j.type = 'text' AND j.key = 'model'
        AND trim(json_extract(automations.rule, j.path || '.cli')) = 'opencode'
        AND (trim(j.atom) LIKE 'opencode/%' OR (trim(j.atom) != '' AND trim(j.atom) NOT LIKE '%/%'))) ELSE 0 END;

-- The rest name a CLI and its model in one string, cli/model. json_tree quotes
-- a key with an underscore in a path, hence the replace().
UPDATE server_settings SET value = (
    WITH RECURSIVE
        hit(n, path) AS (
            SELECT row_number() OVER (ORDER BY j.id), j.fullkey FROM json_tree(server_settings.value) j
            WHERE j.type = 'text' AND j.path = '$.models'
        AND j.atom LIKE 'opencode/_%' AND (j.atom NOT LIKE 'opencode/%/%' OR j.atom LIKE 'opencode/opencode/%')),
        fold(n, doc) AS (
            SELECT 0, server_settings.value
            UNION ALL
            SELECT hit.n, json_set(fold.doc, hit.path, 'opencode/openllms/free') FROM fold JOIN hit ON hit.n = fold.n + 1)
    SELECT doc FROM fold ORDER BY n DESC LIMIT 1)
WHERE key = 'audit_models' AND CASE WHEN json_valid(server_settings.value) THEN EXISTS (
    SELECT 1 FROM json_tree(server_settings.value) j
    WHERE j.type = 'text' AND j.path = '$.models'
        AND j.atom LIKE 'opencode/_%' AND (j.atom NOT LIKE 'opencode/%/%' OR j.atom LIKE 'opencode/opencode/%')) ELSE 0 END;

UPDATE objectives SET judge_models = (
    WITH RECURSIVE
        hit(n, path) AS (
            SELECT row_number() OVER (ORDER BY j.id), j.fullkey FROM json_tree(objectives.judge_models) j
            WHERE j.type = 'text' AND j.path = '$'
        AND j.atom LIKE 'opencode/_%' AND (j.atom NOT LIKE 'opencode/%/%' OR j.atom LIKE 'opencode/opencode/%')),
        fold(n, doc) AS (
            SELECT 0, objectives.judge_models
            UNION ALL
            SELECT hit.n, json_set(fold.doc, hit.path, 'opencode/openllms/free') FROM fold JOIN hit ON hit.n = fold.n + 1)
    SELECT doc FROM fold ORDER BY n DESC LIMIT 1)
WHERE CASE WHEN json_valid(objectives.judge_models) THEN EXISTS (
    SELECT 1 FROM json_tree(objectives.judge_models) j
    WHERE j.type = 'text' AND j.path = '$'
        AND j.atom LIKE 'opencode/_%' AND (j.atom NOT LIKE 'opencode/%/%' OR j.atom LIKE 'opencode/opencode/%')) ELSE 0 END;

UPDATE autopilot_settings SET limits = (
    WITH RECURSIVE
        hit(n, path) AS (
            SELECT row_number() OVER (ORDER BY j.id), j.fullkey FROM json_tree(autopilot_settings.limits) j
            WHERE j.type = 'text' AND j.path = '$' AND j.key = 'review_model'
        AND j.atom LIKE 'opencode/_%' AND (j.atom NOT LIKE 'opencode/%/%' OR j.atom LIKE 'opencode/opencode/%')),
        fold(n, doc) AS (
            SELECT 0, autopilot_settings.limits
            UNION ALL
            SELECT hit.n, json_set(fold.doc, hit.path, 'opencode/openllms/free') FROM fold JOIN hit ON hit.n = fold.n + 1)
    SELECT doc FROM fold ORDER BY n DESC LIMIT 1)
WHERE CASE WHEN json_valid(autopilot_settings.limits) THEN EXISTS (
    SELECT 1 FROM json_tree(autopilot_settings.limits) j
    WHERE j.type = 'text' AND j.path = '$' AND j.key = 'review_model'
        AND j.atom LIKE 'opencode/_%' AND (j.atom NOT LIKE 'opencode/%/%' OR j.atom LIKE 'opencode/opencode/%')) ELSE 0 END;

UPDATE user_pipeline_defaults SET overrides_json = (
    WITH RECURSIVE
        hit(n, path) AS (
            SELECT row_number() OVER (ORDER BY j.id), j.fullkey FROM json_tree(user_pipeline_defaults.overrides_json) j
            WHERE j.type = 'text' AND replace(j.path, '"', '') = '$.multi_model.family_targets'
        AND j.atom LIKE 'opencode/_%' AND (j.atom NOT LIKE 'opencode/%/%' OR j.atom LIKE 'opencode/opencode/%')),
        fold(n, doc) AS (
            SELECT 0, user_pipeline_defaults.overrides_json
            UNION ALL
            SELECT hit.n, json_set(fold.doc, hit.path, 'opencode/openllms/free') FROM fold JOIN hit ON hit.n = fold.n + 1)
    SELECT doc FROM fold ORDER BY n DESC LIMIT 1)
WHERE CASE WHEN json_valid(user_pipeline_defaults.overrides_json) THEN EXISTS (
    SELECT 1 FROM json_tree(user_pipeline_defaults.overrides_json) j
    WHERE j.type = 'text' AND replace(j.path, '"', '') = '$.multi_model.family_targets'
        AND j.atom LIKE 'opencode/_%' AND (j.atom NOT LIKE 'opencode/%/%' OR j.atom LIKE 'opencode/opencode/%')) ELSE 0 END;

UPDATE quality_pipelines SET overrides_json = (
    WITH RECURSIVE
        hit(n, path) AS (
            SELECT row_number() OVER (ORDER BY j.id), j.fullkey FROM json_tree(quality_pipelines.overrides_json) j
            WHERE j.type = 'text' AND replace(j.path, '"', '') = '$.multi_model.family_targets'
        AND j.atom LIKE 'opencode/_%' AND (j.atom NOT LIKE 'opencode/%/%' OR j.atom LIKE 'opencode/opencode/%')),
        fold(n, doc) AS (
            SELECT 0, quality_pipelines.overrides_json
            UNION ALL
            SELECT hit.n, json_set(fold.doc, hit.path, 'opencode/openllms/free') FROM fold JOIN hit ON hit.n = fold.n + 1)
    SELECT doc FROM fold ORDER BY n DESC LIMIT 1)
WHERE CASE WHEN json_valid(quality_pipelines.overrides_json) THEN EXISTS (
    SELECT 1 FROM json_tree(quality_pipelines.overrides_json) j
    WHERE j.type = 'text' AND replace(j.path, '"', '') = '$.multi_model.family_targets'
        AND j.atom LIKE 'opencode/_%' AND (j.atom NOT LIKE 'opencode/%/%' OR j.atom LIKE 'opencode/opencode/%')) ELSE 0 END;

UPDATE workflows SET steps = (
    WITH RECURSIVE
        hit(n, path) AS (
            SELECT row_number() OVER (ORDER BY j.id), j.fullkey FROM json_tree(workflows.steps) j
            WHERE j.type = 'text' AND j.key IN ('first_review_model', 'followup_review_model')
        AND j.atom LIKE 'opencode/_%' AND (j.atom NOT LIKE 'opencode/%/%' OR j.atom LIKE 'opencode/opencode/%')),
        fold(n, doc) AS (
            SELECT 0, workflows.steps
            UNION ALL
            SELECT hit.n, json_set(fold.doc, hit.path, 'opencode/openllms/free') FROM fold JOIN hit ON hit.n = fold.n + 1)
    SELECT doc FROM fold ORDER BY n DESC LIMIT 1)
WHERE CASE WHEN json_valid(workflows.steps) THEN EXISTS (
    SELECT 1 FROM json_tree(workflows.steps) j
    WHERE j.type = 'text' AND j.key IN ('first_review_model', 'followup_review_model')
        AND j.atom LIKE 'opencode/_%' AND (j.atom NOT LIKE 'opencode/%/%' OR j.atom LIKE 'opencode/opencode/%')) ELSE 0 END;

UPDATE structured_configs SET config_json = (
    WITH RECURSIVE
        hit(n, path) AS (
            SELECT row_number() OVER (ORDER BY j.id), j.fullkey FROM json_tree(structured_configs.config_json) j
            WHERE j.type = 'text' AND j.key IN ('first_review_model', 'followup_review_model')
        AND j.atom LIKE 'opencode/_%' AND (j.atom NOT LIKE 'opencode/%/%' OR j.atom LIKE 'opencode/opencode/%')),
        fold(n, doc) AS (
            SELECT 0, structured_configs.config_json
            UNION ALL
            SELECT hit.n, json_set(fold.doc, hit.path, 'opencode/openllms/free') FROM fold JOIN hit ON hit.n = fold.n + 1)
    SELECT doc FROM fold ORDER BY n DESC LIMIT 1)
WHERE CASE WHEN json_valid(structured_configs.config_json) THEN EXISTS (
    SELECT 1 FROM json_tree(structured_configs.config_json) j
    WHERE j.type = 'text' AND j.key IN ('first_review_model', 'followup_review_model')
        AND j.atom LIKE 'opencode/_%' AND (j.atom NOT LIKE 'opencode/%/%' OR j.atom LIKE 'opencode/opencode/%')) ELSE 0 END;

-- A stage still under way reads its models again; a finished one is history.
UPDATE structured_stage_runs SET first_review_model = 'opencode/openllms/free'
    WHERE state IN ('pending', 'working', 'reviewing', 'revising')
        AND first_review_model LIKE 'opencode/_%' AND (first_review_model NOT LIKE 'opencode/%/%' OR first_review_model LIKE 'opencode/opencode/%');
UPDATE structured_stage_runs SET followup_review_model = 'opencode/openllms/free'
    WHERE state IN ('pending', 'working', 'reviewing', 'revising')
        AND followup_review_model LIKE 'opencode/_%' AND (followup_review_model NOT LIKE 'opencode/%/%' OR followup_review_model LIKE 'opencode/opencode/%');
