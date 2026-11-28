-- Regions a check runs from. Empty means every agent available to the org.
ALTER TABLE checks ADD COLUMN regions text[] NOT NULL DEFAULT '{}';
-- Agent region labels are normalized (lowercase, a-z0-9-) from now on.
UPDATE agents SET region = lower(regexp_replace(trim(region), '[^A-Za-z0-9-]+', '-', 'g'));
