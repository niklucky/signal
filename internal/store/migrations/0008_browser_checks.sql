-- Browser checks (M3a): agents advertise what they can run, and results of
-- browser checks carry page health details.
ALTER TABLE agents ADD COLUMN capabilities text[] NOT NULL DEFAULT '{}';
ALTER TABLE results ADD COLUMN browser jsonb;
