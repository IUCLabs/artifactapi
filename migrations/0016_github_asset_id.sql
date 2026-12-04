-- Private GitHub App repos download release assets through the asset API,
-- keyed by the asset id recorded at sync; sync records the repo's visibility.
ALTER TABLE rpm_metadata    ADD COLUMN IF NOT EXISTS asset_id BIGINT NOT NULL DEFAULT 0;
ALTER TABLE deb_metadata    ADD COLUMN IF NOT EXISTS asset_id BIGINT NOT NULL DEFAULT 0;
ALTER TABLE alpine_metadata ADD COLUMN IF NOT EXISTS asset_id BIGINT NOT NULL DEFAULT 0;
ALTER TABLE github_rpm_sync_state    ADD COLUMN IF NOT EXISTS private BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE github_deb_sync_state    ADD COLUMN IF NOT EXISTS private BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE github_alpine_sync_state ADD COLUMN IF NOT EXISTS private BOOLEAN NOT NULL DEFAULT FALSE;
