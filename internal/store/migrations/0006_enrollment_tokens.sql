-- One-time (or few-time) tokens that let an agent register itself.
-- org_id NULL enrolls agents into the shared pool (CLI only).
CREATE TABLE enrollment_tokens (
    id         bigserial PRIMARY KEY,
    org_id     bigint REFERENCES orgs (id) ON DELETE CASCADE,
    token_hash bytea NOT NULL UNIQUE,
    region     text NOT NULL DEFAULT '',
    uses_left  integer NOT NULL CHECK (uses_left >= 0),
    expires_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX enrollment_tokens_org_id ON enrollment_tokens (org_id);
