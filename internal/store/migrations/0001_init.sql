CREATE TABLE orgs (
    id         bigserial PRIMARY KEY,
    name       text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE users (
    id            bigserial PRIMARY KEY,
    email         text NOT NULL,
    password_hash text NOT NULL,
    created_at    timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX users_email_key ON users (lower(email));

CREATE TABLE memberships (
    org_id     bigint NOT NULL REFERENCES orgs (id) ON DELETE CASCADE,
    user_id    bigint NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    role       text NOT NULL DEFAULT 'owner',
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (org_id, user_id)
);

CREATE TABLE sessions (
    token_hash bytea PRIMARY KEY,
    user_id    bigint NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    org_id     bigint NOT NULL REFERENCES orgs (id) ON DELETE CASCADE,
    expires_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX sessions_expires_at ON sessions (expires_at);

-- org_id NULL marks a shared agent that runs checks for every org.
CREATE TABLE agents (
    id           bigserial PRIMARY KEY,
    org_id       bigint REFERENCES orgs (id) ON DELETE CASCADE,
    name         text NOT NULL,
    region       text NOT NULL DEFAULT '',
    token_hash   bytea NOT NULL UNIQUE,
    version      text NOT NULL DEFAULT '',
    hostname     text NOT NULL DEFAULT '',
    last_seen_at timestamptz,
    created_at   timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX agents_org_id ON agents (org_id);

CREATE TABLE checks (
    id               bigserial PRIMARY KEY,
    org_id           bigint NOT NULL REFERENCES orgs (id) ON DELETE CASCADE,
    name             text NOT NULL,
    type             text NOT NULL DEFAULT 'http',
    enabled          boolean NOT NULL DEFAULT true,
    interval_seconds integer NOT NULL,
    timeout_ms       integer NOT NULL,
    -- Secret header values are stored encrypted (enc:v1:...).
    config           jsonb NOT NULL,
    created_at       timestamptz NOT NULL DEFAULT now(),
    updated_at       timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX checks_org_id ON checks (org_id);

CREATE TABLE results (
    id             bigserial PRIMARY KEY,
    check_id       bigint NOT NULL REFERENCES checks (id) ON DELETE CASCADE,
    agent_id       bigint NOT NULL REFERENCES agents (id) ON DELETE CASCADE,
    started_at     timestamptz NOT NULL,
    ok             boolean NOT NULL,
    status_code    integer NOT NULL DEFAULT 0,
    error          text NOT NULL DEFAULT '',
    total_ms       real NOT NULL DEFAULT 0,
    dns_ms         real NOT NULL DEFAULT 0,
    connect_ms     real NOT NULL DEFAULT 0,
    tls_ms         real NOT NULL DEFAULT 0,
    ttfb_ms        real NOT NULL DEFAULT 0,
    body_size      bigint NOT NULL DEFAULT 0,
    tls_expires_at timestamptz,
    assertions     jsonb
);
CREATE INDEX results_check_started ON results (check_id, started_at DESC);
CREATE INDEX results_started_at ON results (started_at);
CREATE INDEX results_agent_id ON results (agent_id);
