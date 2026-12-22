-- Shared merged index.yaml for helm virtuals, built in the background by any
-- replica under a lease so requests only ever serve stored bytes (#54).
-- fingerprint names the member state the index was built from; NULL forces a
-- rebuild. prev_index_hash keeps the replaced blob from gc while it is served.
-- included_members lists the members the current index was built from;
-- attempt_fingerprint is the state the last unpublished build tried, which
-- build_retry_at gates and build_failures counts failures of.
CREATE TABLE IF NOT EXISTS virtual_helm_index (
	virtual_name        TEXT PRIMARY KEY REFERENCES virtuals(name) ON DELETE CASCADE,
	fingerprint         TEXT,
	index_hash          TEXT,
	prev_index_hash     TEXT,
	included_members    TEXT[] NOT NULL DEFAULT '{}',
	built_at            TIMESTAMPTZ,
	build_lease_owner   TEXT NOT NULL DEFAULT '',
	build_lease_expires TIMESTAMPTZ,
	build_failures      INT NOT NULL DEFAULT 0,
	build_retry_at      TIMESTAMPTZ,
	attempt_fingerprint TEXT
);
