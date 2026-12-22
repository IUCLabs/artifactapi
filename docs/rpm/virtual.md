# `rpm` virtual

An rpm virtual serves one yum/dnf repository over local, remote and github_rpm
members at `/api/v1/virtual/<name>/`.

- `primary`, `filelists` and `other` are merged; on a duplicate NEVRA the
  earlier member in `members` wins.
- Package locations point at the virtual (`<member>/<path>`), which 302s to the
  owning member's own route.
- Upload to a local member directly; the virtual is read-only.

```hcl
resource "artifactapi_virtual" "rpm" {
  name         = "rpm-custom-f44"
  package_type = "rpm"
  members      = [artifactapi_local_rpm.internal.name, artifactapi_remote_github_rpm.tool.name]
}
```

```ini
[rpm-custom]
name=rpm-custom
baseurl=https://artifactapi.example.com/api/v1/virtual/rpm-custom-f44
gpgcheck=0
```

## Repodata

The merged repodata is prebuilt and shared by every replica, in the same store
as [local rpm](local.md#repodata) and the github_rpm
[repodata cache](remote-github.md#repodata-cache):

- Requests never build or merge. A virtual with no set yet waits up to 5
  seconds for the first build, then answers `503` with `Retry-After`.
- Each replica checks every rpm virtual at startup and every 30 seconds. It
  reads each member's state: the published set of a local rpm repo or a
  `cache_repodata` github_rpm remote, the `rpm_metadata` row count and
  generation of any other github_rpm remote (both database reads), or the
  `repomd.xml` of a proxied member (fetched through the member's own route, 20
  second limit). A proxied rpm remote is always read through its route, even
  with `cache_repodata` set. A shared member whose own set is invalidated, or
  a github_rpm remote that has never synced, is not ready; a synced github_rpm
  remote with no packages is ready and adds nothing.
  The member list, its order and each member's state make the virtual's
  fingerprint; when it differs from the published set's, one replica claims the
  build lease, merges and publishes. Up to 4 virtuals refresh at once per
  replica, so one slow build never holds up the rest.
- When a local rpm repo or `cache_repodata` github_rpm member publishes a new
  set, the replica that published it rebuilds every rpm virtual listing it
  about 1.5 seconds later rather than at the next check. Other replicas pick
  the change up at their next check.
- A member whose remote no longer exists is left out, as if removed from
  `members`, and a warning is logged.
- A build reads shared members' files from the blob store and other members'
  files through their own routes (in parallel with `parallel_fetch`), each
  member within 3 minutes. A failed build keeps the current set and backs off
  from 30 seconds up to 10 minutes before retrying the same fingerprint; a
  changed fingerprint builds at once. A crashed builder's lease expires after
  5 minutes.
- When a shared member's file is missing from the blob store, the build
  invalidates that member's set and wakes its builder on this replica (the
  local repodata builder, or the github_rpm syncer). The member reads not
  ready until it republishes, and its publish then rebuilds the virtual, with
  no request to the member needed.
- A member that is not ready (cold, erroring or slow) never shrinks the
  virtual: while a member that fed the published set is not ready, the set is
  kept as is, even if other members change or a missing blob forced a
  rebuild. A file whose blob is missing keeps answering `503` until that
  member is back. Remove a member that stays broken from `members` to let the
  virtual update again.
- On a cold start the first set is built from the members that are ready, so
  a virtual serves as soon as any member does. A member that becomes ready
  later changes the fingerprint and is merged in on the next check. A virtual
  with no ready member publishes nothing; one with no members, or whose members
  were all deleted, publishes an empty repo.
- A change to a proxied member shows within about 30 seconds, plus that
  member's `mutable_ttl`, since its `repomd.xml` is read through its own route.
- `repomd.xml` is always the current set's. A data file is served only when the
  checksum in its name belongs to the current set or the one it replaced; any
  other checksum is `404`.
- gc keeps the current set and the previous set's data files. Deleting the
  virtual, or changing its type, drops its set.
- `serve_stale` on a member has no effect here; the kept set does that job.
