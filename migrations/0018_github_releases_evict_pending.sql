-- A github_* remote whose repo went private owes an eviction of the repo's
-- downloads from its releases_remote until one succeeds after the flip.
ALTER TABLE github_rpm_sync_state    ADD COLUMN IF NOT EXISTS releases_evict_pending BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE github_deb_sync_state    ADD COLUMN IF NOT EXISTS releases_evict_pending BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE github_alpine_sync_state ADD COLUMN IF NOT EXISTS releases_evict_pending BOOLEAN NOT NULL DEFAULT FALSE;
