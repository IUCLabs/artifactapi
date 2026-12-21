-- github_rpm_repodata also holds local rpm repos' repodata, so it drops the
-- github_ prefix. Guarded so a re-run over the renamed table is a no-op.
DO $$
BEGIN
	IF to_regclass('github_rpm_repodata') IS NOT NULL AND to_regclass('rpm_repodata') IS NULL THEN
		ALTER TABLE github_rpm_repodata RENAME TO rpm_repodata;
		ALTER TABLE rpm_repodata RENAME CONSTRAINT github_rpm_repodata_pkey TO rpm_repodata_pkey;
		ALTER TABLE rpm_repodata RENAME CONSTRAINT github_rpm_repodata_remote_name_fkey TO rpm_repodata_remote_name_fkey;
	END IF;
END $$;
