CREATE TABLE projects (
    id     bigserial PRIMARY KEY,
    org_id bigint NOT NULL REFERENCES orgs (id) ON DELETE CASCADE,
    name   text NOT NULL CHECK (char_length(name) BETWEEN 1 AND 100),
    UNIQUE (org_id, id)
);
CREATE UNIQUE INDEX projects_org_name_key ON projects (org_id, lower(name));

-- Membership is separate from the check so moving it does not change its
-- revision or invalidate the results used to evaluate alerts.
ALTER TABLE checks ADD CONSTRAINT checks_org_id_id_key UNIQUE (org_id, id);
CREATE TABLE check_projects (
    org_id     bigint NOT NULL,
    check_id   bigint PRIMARY KEY,
    project_id bigint NOT NULL,
    FOREIGN KEY (org_id, check_id) REFERENCES checks (org_id, id) ON DELETE CASCADE,
    FOREIGN KEY (org_id, project_id) REFERENCES projects (org_id, id) ON DELETE CASCADE
);
CREATE INDEX check_projects_by_project ON check_projects (org_id, project_id);
