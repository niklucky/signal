-- Hourly rollups of results, kept much longer than raw results.
-- Latency columns describe successful runs only. hist is a log-scale
-- histogram of total_ms for successful runs ({bucket: count}, see
-- store.HistBuckets), mergeable across hours and agents for percentiles.
CREATE TABLE results_hourly (
    check_id   bigint NOT NULL REFERENCES checks (id) ON DELETE CASCADE,
    hour       timestamptz NOT NULL,
    agent_id   bigint NOT NULL REFERENCES agents (id) ON DELETE CASCADE,
    runs       integer NOT NULL,
    ok_runs    integer NOT NULL,
    avg_ms     real,
    dns_ms     real,
    connect_ms real,
    tls_ms     real,
    ttfb_ms    real,
    hist       jsonb,
    -- (check_id, hour) leads so range reads per check use the primary key.
    PRIMARY KEY (check_id, hour, agent_id)
);
CREATE INDEX results_hourly_hour ON results_hourly (hour);
CREATE INDEX results_hourly_agent_id ON results_hourly (agent_id);

-- Hours that received results after they left the recent rollup window
-- (agents buffer results while offline). Marked on ingest, consumed by the
-- rollup job. No foreign keys: a mark for a deleted check is harmless.
CREATE TABLE rollup_dirty (
    check_id bigint NOT NULL,
    agent_id bigint NOT NULL,
    hour     timestamptz NOT NULL,
    PRIMARY KEY (check_id, agent_id, hour)
);

-- Progress of background rollup work (e.g. the backfill of raw history
-- that existed before rollups).
CREATE TABLE rollup_state (
    key   text PRIMARY KEY,
    value timestamptz NOT NULL
);
