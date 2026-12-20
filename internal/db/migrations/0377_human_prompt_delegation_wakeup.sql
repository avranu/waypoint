-- Preserve verified human-prompt provenance across T3 Code delegated-task
-- wakeups without recording wakeups as human prompts (WP-2536).
--
-- delegation_human_prompt_id remembers the session's uninterrupted verified
-- human prompt across Stop so T3 delegated-task wakeups can restore
-- active_human_prompt_id while idle writes after Stop remain fail-closed.
ALTER TABLE agent_sessions ADD COLUMN delegation_human_prompt_id INTEGER REFERENCES session_human_prompts(id) ON DELETE SET NULL;

-- The rows recorded from T3 Code delegated-task wakeups before they were
-- told from a person's prompt. One list, read by every statement below, and
-- the same reading as isDelegatedTaskWakeup (internal/core): once any
-- <t3_code_instructions> block and <user_request> tag are stripped, the
-- first line starts, in this case exactly (GLOB, not LIKE), with either
--   Delegated task node:delegated-task:
--   Delegated task ID [(TITLE)] in child thread THREAD [STATUS]
-- where ID and THREAD hold no space, TITLE's brackets close before
-- " in child thread" with at most one more pair inside them, and STATUS is
-- any word of letters, digits, _ and -. Go normalises each line first (runs
-- of whitespace, escape sequences, format characters) and this reads the
-- text as stored, so a second form whose line holds a control character, or
-- whose ID or THREAD holds anything but printable ASCII, is left linked: a
-- wakeup left linked is as it was, a person's prompt unlinked is lost.
-- TestDelegatedTaskWakeupMigrationReadsAsGo holds the two readings together.
CREATE TEMP TABLE wp2536_wakeups AS
WITH RECURSIVE
unwrapped(id, b) AS (
    SELECT id, CASE WHEN body GLOB '<t3_code_instructions>*' AND instr(body, '</t3_code_instructions>') > 0
        THEN ltrim(substr(body, instr(body, '</t3_code_instructions>') + 23), char(9, 10, 12, 13, 32))
        ELSE body END
    FROM session_human_prompts),
request(id, b) AS (
    SELECT id, CASE WHEN b GLOB '<user_request>*' THEN ltrim(substr(b, 15), char(9, 10, 12, 13, 32)) ELSE b END
    FROM unwrapped),
head(id, line) AS (
    SELECT id, rtrim(CASE WHEN instr(b, char(10)) > 0 THEN substr(b, 1, instr(b, char(10)) - 1) ELSE b END, char(9, 13, 32))
    FROM request),
-- rest: what follows "Delegated task ID ".
named(id, rest) AS (
    SELECT id, substr(line, 16 + instr(substr(line, 16), ' '))
    FROM head
    WHERE line GLOB 'Delegated task *'
        AND line NOT GLOB '*[' || char(1) || '-' || char(31) || char(127) || ']*'
        AND instr(substr(line, 16), ' ') > 1
        AND substr(line, 16, instr(substr(line, 16), ' ') - 1) NOT GLOB '*[^!-~]*'),
-- A title is read a character at a time from its opening bracket: depth is
-- how many brackets are open inside it, and the row where it reaches -1 is
-- the bracket that closes the title. A second bracket inside one (depth 2)
-- or the end of the line ends the reading with no title found.
title(id, rest, pos, depth) AS (
    SELECT id, rest, 1, 0 FROM named WHERE rest GLOB '(*'
    UNION ALL
    SELECT id, rest, pos + 1, depth + CASE substr(rest, pos + 1, 1) WHEN '(' THEN 1 WHEN ')' THEN -1 ELSE 0 END
    FROM title
    WHERE pos < length(rest) AND depth BETWEEN 0 AND 1),
-- after: what follows " in child thread ".
threaded(id, after) AS (
    SELECT id, substr(rest, 17) FROM named WHERE rest GLOB 'in child thread *'
    UNION ALL
    SELECT id, substr(rest, pos + 18) FROM title WHERE depth = -1 AND substr(rest, pos + 1) GLOB ' in child thread *'),
-- status: what follows "THREAD ".
ended(id, status) AS (
    SELECT id, substr(after, instr(after, ' ') + 1)
    FROM threaded
    WHERE instr(after, ' ') > 1 AND substr(after, 1, instr(after, ' ') - 1) NOT GLOB '*[^!-~]*')
SELECT id FROM head WHERE line GLOB 'Delegated task node:delegated-task:*'
UNION
SELECT id FROM ended
WHERE status GLOB '[[]*' AND instr(status, ']') > 2
    AND substr(status, 2, instr(status, ']') - 2) NOT GLOB '*[^a-zA-Z0-9_-]*';

-- The safety screen's verdict is for the text it read (its hash), and a
-- linked prompt is part of that text; a task below one in its chain was read
-- as written for a person's prompt, which ends the chain (lineageWalk). So
-- the verdicts of the tasks about to lose a link (their own, or a comment's)
-- and of the tasks written from them no longer say anything, and agents
-- wait on them as unscreened. Make each older than its task's last change,
-- as 0138 did: the sweep then screens the To Do ones again, and any other
-- is screened when it next changes or is reopened. Left as they were, the
-- sweep would pass them by for good (audit 5223.1).
WITH RECURSIVE below(id, n) AS (
    SELECT id, 0 FROM issues WHERE human_prompt_id IN (SELECT id FROM wp2536_wakeups)
    UNION
    SELECT issue_id, 0 FROM comments WHERE human_prompt_id IN (SELECT id FROM wp2536_wakeups)
    UNION
    SELECT i.id, below.n + 1 FROM issues i JOIN below ON i.origin_issue_id = below.id WHERE below.n < 20)
UPDATE task_safety SET updated_at = (SELECT i.updated_at - 1 FROM issues i WHERE i.id = task_safety.issue_id)
WHERE issue_id IN (SELECT id FROM below);

-- Clear the links to those rows. session_human_prompts itself stays
-- immutable.
UPDATE agent_sessions SET active_human_prompt_id = NULL WHERE active_human_prompt_id IN (SELECT id FROM wp2536_wakeups);
UPDATE issues SET human_prompt_id = NULL WHERE human_prompt_id IN (SELECT id FROM wp2536_wakeups);
UPDATE comments SET human_prompt_id = NULL WHERE human_prompt_id IN (SELECT id FROM wp2536_wakeups);
UPDATE design_notes SET human_prompt_id = NULL WHERE human_prompt_id IN (SELECT id FROM wp2536_wakeups);
UPDATE design_revisions SET human_prompt_id = NULL WHERE human_prompt_id IN (SELECT id FROM wp2536_wakeups);
UPDATE pages SET human_prompt_id = NULL WHERE human_prompt_id IN (SELECT id FROM wp2536_wakeups);


-- Backfill delegation_human_prompt_id ONLY for live non-idle, non-task,
-- non-spawned sessions whose active_human_prompt_id is still non-NULL after
-- unlinking wakeups above. Pre-upgrade Waypoint did not keep a complete log
-- of every event that clears active_human_prompt_id (SessionStart clear or
-- startup on a non-ended session, empty prompts, 24h lapse resumes, trimmed
-- events), so a NULL active_human_prompt_id cannot be distinguished safely
-- from an interrupted, non-human, Waypoint-delivered, or cleared turn. Fail
-- closed rather than resurrecting historical rows from session_human_prompts
-- (audit 5329.1): a session already stopped before this one-time upgrade
-- stays NULL, while in-flight working turns keep their verified prompt
-- across Stop.
UPDATE agent_sessions
SET delegation_human_prompt_id = active_human_prompt_id
WHERE active_human_prompt_id IS NOT NULL
  AND kind != 'task'
  AND spawned_by = ''
  AND state NOT IN ('idle', 'ended')
  AND ended_at IS NULL
  AND last_seen_at > CAST(strftime('%s', 'now') AS INTEGER) * 1000 - 86400000;

DROP TABLE wp2536_wakeups;
