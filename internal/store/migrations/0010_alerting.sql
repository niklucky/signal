-- Alerting (M4a): notification channels per org, an alert rule per check,
-- incidents, and an outbox of notifications to deliver.

-- Alert evidence uses the server's clock (when a result arrived) and only
-- results of the check's current version (0: an agent that does not say).
ALTER TABLE results ADD COLUMN received_at timestamptz NOT NULL DEFAULT now();
ALTER TABLE results ADD COLUMN check_revision bigint NOT NULL DEFAULT 0;
CREATE INDEX results_check_received ON results (check_id, received_at DESC);

CREATE TABLE notification_channels (
    id         bigserial PRIMARY KEY,
    org_id     bigint NOT NULL REFERENCES orgs (id) ON DELETE CASCADE,
    name       text NOT NULL,
    kind       text NOT NULL CHECK (kind IN ('telegram', 'webhook')),
    -- Kind-specific settings; secrets (bot token, signing secret) are
    -- encrypted (enc:v1:) and never rendered back.
    config     jsonb NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX notification_channels_org ON notification_channels (org_id);

-- Kept apart from checks so editing alerts does not change the checks
-- agents run (and their assignment snapshot).
CREATE TABLE alert_rules (
    check_id        bigint PRIMARY KEY REFERENCES checks (id) ON DELETE CASCADE,
    channel_ids     bigint[] NOT NULL DEFAULT '{}',
    -- A location (region, or an agent without one) is failing after this
    -- many failed runs in a row.
    failures        integer NOT NULL DEFAULT 2 CHECK (failures BETWEEN 1 AND 10),
    -- An incident opens when this many locations fail (or all reporting
    -- locations, if fewer report).
    locations       integer NOT NULL DEFAULT 2 CHECK (locations BETWEEN 1 AND 50),
    updated_at      timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE incidents (
    id           bigserial PRIMARY KEY,
    check_id     bigint NOT NULL REFERENCES checks (id) ON DELETE CASCADE,
    opened_at    timestamptz NOT NULL DEFAULT now(),
    resolved_at  timestamptz,
    -- recovered, paused, manual or deleted (empty while open).
    close_reason text NOT NULL DEFAULT '',
    cause        text NOT NULL DEFAULT '',
    locations    text[] NOT NULL DEFAULT '{}',
    -- The channels told it opened; they (only) are told it closed.
    channel_ids  bigint[] NOT NULL DEFAULT '{}'
);
CREATE UNIQUE INDEX incidents_one_open ON incidents (check_id) WHERE resolved_at IS NULL;
CREATE INDEX incidents_check_opened ON incidents (check_id, opened_at DESC);

-- The outbox. Each row carries its message (payload), so it can still be
-- sent after its check and incident are deleted.
CREATE TABLE notifications (
    id              bigserial PRIMARY KEY,
    org_id          bigint NOT NULL REFERENCES orgs (id) ON DELETE CASCADE,
    channel_id      bigint NOT NULL REFERENCES notification_channels (id) ON DELETE CASCADE,
    incident_key    bigint NOT NULL, -- the incident's id, kept after it is deleted
    check_key       bigint NOT NULL, -- the check's id, kept after it is deleted
    event           text NOT NULL CHECK (event IN ('opened', 'resolved')),
    payload         jsonb NOT NULL,
    -- The channel's destination when queued (secrets encrypted): editing a
    -- channel does not redirect queued messages.
    destination     jsonb NOT NULL,
    claimed_until   timestamptz, -- in flight until then
    status          text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'sent', 'failed')),
    attempts        integer NOT NULL DEFAULT 0,
    next_attempt_at timestamptz NOT NULL DEFAULT now(),
    last_error      text NOT NULL DEFAULT '',
    created_at      timestamptz NOT NULL DEFAULT now(),
    sent_at         timestamptz
);
CREATE INDEX notifications_due ON notifications (next_attempt_at) WHERE status = 'pending';
CREATE INDEX notifications_incident ON notifications (incident_key, channel_id);
CREATE INDEX notifications_order ON notifications (check_key, channel_id, id) WHERE status = 'pending';
CREATE INDEX notifications_org_due ON notifications (org_id, next_attempt_at, id) WHERE status = 'pending';
CREATE INDEX notifications_in_flight ON notifications (channel_id, org_id) WHERE status = 'pending' AND claimed_until IS NOT NULL;
