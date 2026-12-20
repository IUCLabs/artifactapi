-- Shared repodata for cache_repodata github_rpm remotes. The files live in S3
-- as content-addressed blobs; this row names the current set, the rpm_metadata
-- fingerprint it was built from, and the lease of the replica rebuilding it.
CREATE TABLE IF NOT EXISTS github_rpm_repodata (
	remote_name         TEXT PRIMARY KEY REFERENCES remotes(name) ON DELETE CASCADE,
	fp_count            BIGINT,
	fp_max_id           BIGINT,
	repomd_hash         TEXT,
	primary_hash        TEXT,
	filelists_hash      TEXT,
	other_hash          TEXT,
	built_at            TIMESTAMPTZ,
	build_lease_owner   TEXT NOT NULL DEFAULT '',
	build_lease_expires TIMESTAMPTZ
);
