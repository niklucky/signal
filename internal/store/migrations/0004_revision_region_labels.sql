-- Monotonic per-check revision: bumped on every write so assignment
-- snapshots change even when two edits share a timestamp.
ALTER TABLE checks ADD COLUMN IF NOT EXISTS revision bigint NOT NULL DEFAULT 1;

-- Canonicalize agent regions to what NormalizeRegion accepts:
-- a-z0-9 and inner '-', no leading/trailing '-', at most 50 characters.
-- Idempotent, so it is safe to re-run.
UPDATE agents SET region = btrim(left(btrim(regexp_replace(lower(region), '[^a-z0-9-]+', '-', 'g'), '-'), 50), '-');
