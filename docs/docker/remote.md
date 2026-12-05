# `docker` remote

Shared classification, TTL and eviction rules: [caching](../common/caching.md).

| Type | Mutable (auto-detected) | Immutable (auto-detected) |
|---|---|---|
| `docker` | tag manifests, `/tags/list` | blobs, digest manifests |

A `429` from the registry or its token endpoint serves the cached copy; with `stale_on_error`, so do network errors and `5xx`. See `stale_on_error` in [caching](../common/caching.md).

Set `vault_credentials_path` for authenticated pull limits; see
[upstream credentials](../../README.md#upstream-credentials-from-vault).

## Terraform

```hcl
resource "artifactapi_remote_docker" "dockerhub" {
  name     = "dockerhub"
  base_url = "https://registry-1.docker.io"

  immutable_ttl    = 0
  mutable_ttl      = 300
  ban_tags_enabled = true
  ban_tags         = ["latest"]

  patterns = [
    "^library/postgres",
    "^library/redis",
  ]
}
```
