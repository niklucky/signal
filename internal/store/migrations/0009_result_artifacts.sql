-- Failure artifacts of browser checks (M3b): a screenshot and the request
-- log, kept apart from results so listing results stays cheap. Only the
-- newest few per check are kept (see Store.PruneArtifacts).
CREATE TABLE result_artifacts (
    result_id   bigint PRIMARY KEY REFERENCES results (id) ON DELETE CASCADE,
    check_id    bigint NOT NULL REFERENCES checks (id) ON DELETE CASCADE,
    screenshot  bytea,
    request_log jsonb,
    created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX result_artifacts_check ON result_artifacts (check_id, result_id DESC);
