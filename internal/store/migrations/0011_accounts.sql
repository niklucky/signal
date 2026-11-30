-- Accounts (M4b): roles and invites.
ALTER TABLE memberships ADD CONSTRAINT memberships_role CHECK (role IN ('owner', 'member'));

CREATE TABLE invites (
    id          bigserial PRIMARY KEY,
    org_id      bigint NOT NULL REFERENCES orgs (id) ON DELETE CASCADE,
    token_hash  bytea NOT NULL UNIQUE,
    -- Who the invite is for, as a label; anyone holding the link can use it.
    note        text NOT NULL DEFAULT '',
    role        text NOT NULL CHECK (role IN ('owner', 'member')),
    created_by  bigint REFERENCES users (id) ON DELETE SET NULL,
    expires_at  timestamptz NOT NULL,
    accepted_at timestamptz,
    accepted_by bigint REFERENCES users (id) ON DELETE SET NULL,
    created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX invites_org ON invites (org_id);
