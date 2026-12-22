# `helm` virtual

```hcl
resource "artifactapi_virtual" "helm" {
  name         = "helm"
  package_type = "helm"
  members      = [artifactapi_remote_helm.jetstack.name]
}
```

## Index

`/api/v1/virtual/<name>/index.yaml` is prebuilt and shared by every replica:

- The merged index is built in the background and stored as a
  content-addressed blob in S3. A database row names the current index, so a
  new replica serves it without merging. Chart urls are stored against a
  placeholder host and rewritten to the requesting host when served; each
  replica keeps the index in memory until it changes.
- Requests never merge. A virtual with no index yet waits up to 20 seconds for
  the first build, then answers `503` with `Retry-After`; one whose first
  build failed (no member reachable) answers `502` at once, until its
  members or a local member's charts change.
- Uploading or deleting a chart in a local member, and creating or updating a
  virtual, rebuilds the affected virtuals' indexes at once. Each replica also
  checks every helm virtual at startup and every 30 seconds, and claims the
  virtual's build lease when its members, a remote member's `base_url` or a
  local member's charts changed, or the index is over 5 minutes old (remote
  upstream changes). Each replica runs up to 3 sweep builds and, separately,
  up to 3 woken builds at once, so a slow upstream never holds up another
  virtual's first build. One replica builds per virtual at a time; a crashed
  builder's lease expires after 5 minutes, and a failed build keeps the
  current index and backs off from 30 seconds up to 10 minutes. The backoff
  only delays retrying the same state: a member or chart change, or the
  5-minute refresh of the index being served, builds at once, and a new
  state's first failure starts the backoff afresh. A change made while
  another replica is building is retried every 5 seconds until that build
  ends, so it is never left for the next check.
- A build missing a member the current index was built from keeps the
  current index while it is under an hour old, retrying every minute without
  counting a failure; past that, with nothing built yet, or once the current
  index's stored copy is found missing from S3, the reachable members are
  published. A transient S3 error serves the replica's in-memory copy, or
  `503` without one, and does not end the hold. A member the current index does not include, one
  already missing or one just added while unreachable, never holds a build,
  so the rest of that edit publishes at once; a member whose remote was
  deleted is skipped, and a virtual whose members were all deleted publishes
  an empty index.
