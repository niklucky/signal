-- Hourly rollups of results, kept much longer than raw results.
-- Latency columns describe successful runs only.
CREATE TABLE results_hourly (
    check_id   bigint NOT NULL REFERENCES checks (id) ON DELETE CASCADE,
    agent_id   bigint NOT NULL REFERENCES agents (id) ON DELETE CASCADE,
    hour       timestamptz NOT NULL,
    runs       integer NOT NULL,
    ok_runs    integer NOT NULL,
    avg_ms     real,
    p50_ms     real,
    p95_ms     real,
    dns_ms     real,
    connect_ms real,
    tls_ms     real,
    ttfb_ms    real,
    PRIMARY KEY (check_id, agent_id, hour)
);
CREATE INDEX results_hourly_hour ON results_hourly (hour);
CREATE INDEX results_hourly_agent_id ON results_hourly (agent_id);
