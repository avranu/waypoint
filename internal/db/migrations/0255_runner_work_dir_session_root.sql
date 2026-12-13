-- WP-2279: facts the server used to guess from path names.
-- runners.work_dir: where the runner makes its jobs' worktrees
-- (<cache>/work), which it removes when each job ends; a command filed from
-- inside one can't run there later.
-- agent_sessions.root: the repository's main checkout, from git's common
-- dir ("" for a worktree of a bare clone, as a runner job's is); the place
-- to run such a command instead.
ALTER TABLE runners ADD COLUMN work_dir TEXT NOT NULL DEFAULT '';
ALTER TABLE agent_sessions ADD COLUMN root TEXT NOT NULL DEFAULT '';
