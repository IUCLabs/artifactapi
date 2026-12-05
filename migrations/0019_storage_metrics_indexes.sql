-- Storage metrics count objects per repo and distinct blob; index-only scans keep that off the heap.
CREATE INDEX IF NOT EXISTS idx_artifacts_remote_content_hash ON artifacts(remote_name, content_hash);
CREATE INDEX IF NOT EXISTS idx_local_files_repo_content_hash ON local_files(repo_name, content_hash);
