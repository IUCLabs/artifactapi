-- Private apk downloads look up one row by arch, name and version.
CREATE INDEX IF NOT EXISTS idx_alpine_metadata_repo_arch_name_version ON alpine_metadata(repo_name, arch, name, version);
