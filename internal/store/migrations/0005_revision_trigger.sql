-- Bump checks.revision in the database on every update, so any writer
-- (including older server versions during a rolling upgrade, or manual SQL)
-- invalidates agent assignment snapshots.
CREATE OR REPLACE FUNCTION checks_bump_revision() RETURNS trigger AS $$
BEGIN
    NEW.revision := OLD.revision + 1;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS checks_bump_revision ON checks;
CREATE TRIGGER checks_bump_revision BEFORE UPDATE ON checks
    FOR EACH ROW EXECUTE FUNCTION checks_bump_revision();
