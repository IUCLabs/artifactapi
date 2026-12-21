-- A per-repo counter bumped in the same transaction as every rpm_metadata row
-- inserted or deleted, so shared repodata detects every change: (count, max id)
-- can come back to a built value when uploads commit out of id order (#58).

-- First: no write escapes the backfill, and rpm_metadata locks before rpm_repodata as in DeleteRemote.
LOCK TABLE rpm_metadata IN SHARE ROW EXCLUSIVE MODE;

CREATE TABLE IF NOT EXISTS rpm_metadata_generation (
	repo_name  TEXT PRIMARY KEY,
	generation BIGINT NOT NULL DEFAULT 0
);

INSERT INTO rpm_metadata_generation (repo_name, generation)
SELECT DISTINCT repo_name, 1 FROM rpm_metadata
ON CONFLICT (repo_name) DO NOTHING;

CREATE OR REPLACE FUNCTION bump_rpm_metadata_generation() RETURNS trigger AS $$
BEGIN
	INSERT INTO rpm_metadata_generation AS g (repo_name, generation)
	VALUES (CASE WHEN TG_OP = 'DELETE' THEN OLD.repo_name ELSE NEW.repo_name END, 1)
	ON CONFLICT (repo_name) DO UPDATE SET generation = g.generation + 1;
	RETURN NULL;
END $$ LANGUAGE plpgsql;

-- Row-level AFTER triggers fire only for rows really inserted or deleted, so an
-- ON CONFLICT DO NOTHING no-op or a delete matching nothing leaves it unchanged.
CREATE OR REPLACE TRIGGER rpm_metadata_generation_bump
	AFTER INSERT OR DELETE ON rpm_metadata
	FOR EACH ROW EXECUTE FUNCTION bump_rpm_metadata_generation();

-- NULL on existing sets forces one rebuild, since they were built under the old fingerprint.
ALTER TABLE rpm_repodata ADD COLUMN IF NOT EXISTS fp_generation BIGINT;
