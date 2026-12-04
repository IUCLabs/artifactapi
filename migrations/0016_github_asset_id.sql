-- GitHub App remotes download private release assets through the asset API,
-- keyed by the asset id recorded at sync. Clearing their ETags makes the next
-- sync record ids on rows derived before this column existed.
ALTER TABLE rpm_metadata    ADD COLUMN IF NOT EXISTS asset_id BIGINT NOT NULL DEFAULT 0;
ALTER TABLE deb_metadata    ADD COLUMN IF NOT EXISTS asset_id BIGINT NOT NULL DEFAULT 0;
ALTER TABLE alpine_metadata ADD COLUMN IF NOT EXISTS asset_id BIGINT NOT NULL DEFAULT 0;
UPDATE github_rpm_sync_state    SET etag = '' WHERE remote_name IN (SELECT name FROM remotes WHERE github_app IS NOT NULL);
UPDATE github_deb_sync_state    SET etag = '' WHERE remote_name IN (SELECT name FROM remotes WHERE github_app IS NOT NULL);
UPDATE github_alpine_sync_state SET etag = '' WHERE remote_name IN (SELECT name FROM remotes WHERE github_app IS NOT NULL);
