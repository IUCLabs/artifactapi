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
  build failed (no member reachable) answers `502` at once.
- Each replica checks every helm virtual at startup and every 30 seconds, and
  claims the virtual's build lease when its members, a remote member's
  `base_url` or a local member's charts changed, or the index is over 5 minutes
  old (remote upstream changes). One replica builds per virtual at a time; a
  crashed builder's lease expires after 5 minutes, and a failed build keeps the
  current index and backs off from 30 seconds up to 10 minutes.
- A build with some members unreachable keeps the current index while it is
  under an hour old; past that, or with nothing built yet, the reachable
  members are published.
