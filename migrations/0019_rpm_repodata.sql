-- Shared repodata for local rpm repos and cache_repodata github_rpm remotes.
-- The files live in S3 as content-addressed blobs; this row names the current
-- set, the data files of the set it replaced (still served to clients holding
-- the previous repomd), the rpm_metadata fingerprint it was built from, and the
-- lease and failure backoff of the replica rebuilding it.
CREATE TABLE IF NOT EXISTS rpm_repodata (
	remote_name         TEXT PRIMARY KEY REFERENCES remotes(name) ON DELETE CASCADE,
	fp_count            BIGINT,
	fp_max_id           BIGINT,
	repomd_hash         TEXT,
	primary_hash        TEXT,
	filelists_hash      TEXT,
	other_hash          TEXT,
	prev_primary_hash   TEXT,
	prev_filelists_hash TEXT,
	prev_other_hash     TEXT,
	built_at            TIMESTAMPTZ,
	build_lease_owner   TEXT NOT NULL DEFAULT '',
	build_lease_expires TIMESTAMPTZ,
	build_failures      INT NOT NULL DEFAULT 0,
	build_retry_at      TIMESTAMPTZ
);
