-- Agents tag each execution so retried batches are not stored twice.
-- NULLs are distinct, so results without a run_id never conflict.
ALTER TABLE results ADD COLUMN run_id text;
CREATE UNIQUE INDEX results_agent_run ON results (agent_id, run_id);
