-- The fingerprint a virtual's current or last failed build claimed, so failure
-- backoff only delays a retry of that same fingerprint, never a changed one.
ALTER TABLE virtual_rpm_repodata ADD COLUMN IF NOT EXISTS build_fingerprint TEXT;
-- Forces a rebuild while fingerprint still records which members fed the set.
ALTER TABLE virtual_rpm_repodata ADD COLUMN IF NOT EXISTS invalidated BOOLEAN NOT NULL DEFAULT false;
