-- Private apk downloads look up one row by arch, name and version; the
-- (repo_name, arch) index from 0001 is a prefix of it.
CREATE INDEX IF NOT EXISTS idx_alpine_metadata_repo_arch_name_version ON alpine_metadata(repo_name, arch, name, version);
DROP INDEX IF EXISTS idx_alpine_metadata_repo_arch;
