# Local rpm repository

A local `rpm` repo is a real yum/dnf repository: `PUT` a package to
`/api/v2/remotes/<repo>/files/<name>.rpm` and it is stored under `Packages/`,
its header is parsed into metadata rows, and `repodata/` is served at
`/api/v1/local/<repo>/repodata/repomd.xml`. A path that already exists answers
`409`; delete the package first to replace it. Add the local as a member of an
rpm virtual to serve it alongside remotes.

```bash
curl -fsSL --upload-file mypkg-1.0-1.x86_64.rpm \
  https://artifactapi.example.com/api/v2/remotes/<repo>/files/mypkg-1.0-1.x86_64.rpm
curl -fsSL -X DELETE \
  https://artifactapi.example.com/api/v2/remotes/<repo>/files/Packages/mypkg-1.0-1.x86_64.rpm
```

```ini
[myrepo]
name=myrepo
baseurl=https://artifactapi.example.com/api/v1/local/<repo>
gpgcheck=0
```

## Repodata

Repodata is always prebuilt and shared by every replica; there is no flag. It
uses the same store as the github_rpm
[repodata cache](remote-github.md#repodata-cache):

- `repomd.xml` and its `primary`/`filelists`/`other` files are built in the
  background and stored as content-addressed blobs in S3. A database row names
  the current set, so a new replica serves it without building.
- Requests never build. A repo with no set yet waits up to 5 seconds for the
  first build, then answers `503` with `Retry-After`. A repo with no packages
  publishes a valid empty index.
- Each replica checks every local rpm repo at startup and every 30 seconds,
  and claims the repo's build lease when its package set changed since the last
  build (row count + newest id). One replica builds per repo at a time; a
  crashed builder's lease expires after 5 minutes, and a failed build keeps the
  current set and backs off from 30 seconds up to 10 minutes.
- An upload or delete wakes the builder for that repo. The wake waits 1.5
  seconds so a burst of uploads rebuilds the repo once, and is served between
  repos of a running sweep rather than after it, so a change normally shows
  within a few seconds of its metadata being stored. Upload metadata is
  parsed after the `201`, so there is a short window where `repodata/` does not
  list a package that is already downloadable.
- `repomd.xml` is always the current set's. A data file is served only when the
  checksum in its name belongs to the current set or the one it replaced, so a
  client that fetched `repomd.xml` just before a rebuild still gets the files it
  references; any other checksum is `404`.
- gc keeps the current set and the previous set's data files. Deleting the repo
  drops its set, and gc reaps the files.
