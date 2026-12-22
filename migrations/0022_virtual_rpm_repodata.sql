-- Shared merged repodata for rpm virtuals, built once by any replica under a
-- lease like rpm_repodata. fingerprint names the member state the current set
-- was built from; NULL forces a rebuild.
CREATE TABLE IF NOT EXISTS virtual_rpm_repodata (
	virtual_name        TEXT PRIMARY KEY REFERENCES virtuals(name) ON DELETE CASCADE,
	fingerprint         TEXT,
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
