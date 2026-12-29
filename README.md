# ArtifactAPI

Caching proxy for package repositories. Single Go binary, 12 package types, content-addressable storage, managed by Terraform.

## Quick Start

```bash
# Start backing services
docker compose up -d postgres redis minio

# Build and run
make build
./bin/artifactapi

# Frontend (separate container or dev server)
cd ui && npm install && npm run dev
```

API: `http://localhost:8000` | Frontend: `http://localhost:5173`

## Package Types

Providers classify paths automatically. Users only configure what to proxy and TTLs.

Classification precedence, TTLs and eviction for every remote: [docs/common/caching.md](docs/common/caching.md).
Write authentication and per-client token usage: [docs/common/auth.md](docs/common/auth.md).

Each type's paths, Terraform examples and local/virtual behaviour are in `docs/<type>/`:

- `alpine`: [remote](docs/alpine/remote.md), [remote-github](docs/alpine/remote-github.md), [virtual](docs/alpine/virtual.md)
- `ansible`: [remote](docs/ansible/remote.md), [local](docs/ansible/local.md), [virtual](docs/ansible/virtual.md)
- `cargo`: [remote](docs/cargo/remote.md)
- `deb`: [remote](docs/deb/remote.md), [remote-github](docs/deb/remote-github.md), [virtual](docs/deb/virtual.md)
- `docker`: [remote](docs/docker/remote.md), [local](docs/docker/local.md)
- `generic`: [remote](docs/generic/remote.md)
- `gems`: [remote](docs/gems/remote.md), [local](docs/gems/local.md), [virtual](docs/gems/virtual.md)
- `goproxy`: [remote](docs/goproxy/remote.md), [local](docs/goproxy/local.md), [virtual](docs/goproxy/virtual.md); proxies the `sum.golang.org` [checksum database](docs/goproxy/remote.md#checksum-database)
- `helm`: [remote](docs/helm/remote.md), [local](docs/helm/local.md), [virtual](docs/helm/virtual.md)
- `npm`: [remote](docs/npm/remote.md), [local](docs/npm/local.md), [virtual](docs/npm/virtual.md)
- `nuget`: [remote](docs/nuget/remote.md)
- `puppet`: [remote](docs/puppet/remote.md), [local](docs/puppet/local.md), [virtual](docs/puppet/virtual.md)
- `pypi`: [remote](docs/pypi/remote.md)
- `rpm`: [remote](docs/rpm/remote.md), [remote-github](docs/rpm/remote-github.md), [local](docs/rpm/local.md), [virtual](docs/rpm/virtual.md)
- `terraform`: [remote](docs/terraform/remote.md), [local](docs/terraform/local.md)
- `vcs`: [remote](docs/vcs/remote.md)

### GitHub authentication

Anonymous GitHub is capped at **60 requests/hour** and cannot read private
repositories. Configure a **server-level GitHub credential** to raise the ceiling
to roughly **5000 requests/hour** and to read private-repo release assets. The
credential is a process-wide machine identity applied by default to *every*
outbound GitHub request — the releases scan, the ranged asset-header fetches, and
the generic-github byte proxy that streams private release assets.

The credential is read from the environment (deliver it from a Vault or
Kubernetes secret). It is **never** stored per-remote in the database, **never**
returned by any API, and **never** logged. Configure **exactly one** mode.

**Precedence.** A remote's own `username`/`password` credential still wins for
that remote's requests; the server credential is the default for everything else.
With no credential configured at all, requests stay anonymous (current behavior).
Partial configuration (e.g. an App id with no private key) is a **startup error**
— artifactapi fails closed rather than silently falling back to anonymous.

Both modes share the syncer's single global rate limiter, so a token simply
raises the effective GitHub ceiling; the default limiter settings stay safe.

#### Mode 1 — Personal Access Token (minimum viable, recommended for free accounts)

Set `GITHUB_TOKEN`. It is sent as `Authorization: Bearer <token>`.

Recommended free-account setup — a **fine-grained PAT** scoped to just the target
repositories:

1. GitHub → *Settings → Developer settings → Personal access tokens →
   Fine-grained tokens → Generate new token*.
2. Limit *Repository access* to the specific repo(s) serving releases.
3. Grant repository permissions **Contents: Read-only** and **Metadata:
   Read-only** (Metadata is mandatory and auto-selected).

A classic PAT with the `repo` scope also works but is broader than necessary.

```bash
GITHUB_TOKEN=github_pat_xxxxxxxx
```

#### Mode 2 — GitHub App installation token (proper machine identity)

A GitHub App is not tied to a personal account and can be created and installed on
free personal repos. artifactapi mints a short-lived RS256 **JWT** from the app
private key, exchanges it at `POST /app/installations/{id}/access_tokens` for a
~1-hour **installation access token**, caches that token, and refreshes it a few
minutes before expiry (thread-safe, single-flighted).

1. GitHub → *Settings → Developer settings → GitHub Apps → New GitHub App*.
2. Under *Permissions → Repository permissions* grant **Contents: Read-only**
   (Metadata: Read-only is implied).
3. Generate a **private key** (downloads a PEM) and note the **App ID**.
4. *Install* the App on the account and select the target repositories, then read
   the **Installation ID** from the installation URL
   (`.../settings/installations/<installation-id>`).

```bash
GITHUB_APP_ID=123456
GITHUB_APP_INSTALLATION_ID=7654321
GITHUB_APP_PRIVATE_KEY_PATH=/etc/artifactapi/github-app.pem
# or inline PEM (e.g. mounted from a secret):
# GITHUB_APP_PRIVATE_KEY="-----BEGIN RSA PRIVATE KEY-----\n...\n-----END RSA PRIVATE KEY-----"
```

#### Mode 3 — API-managed GitHub Apps (per remote)

GitHub Apps can also be stored via `/api/v2/github-apps/{name}` and referenced
by name from a remote's `github_app` field (`github_rpm`, `github_deb`,
`github_alpine`, `generic`/`vcs` remotes with a github.com `base_url`, and
`generic` remotes with an `https://raw.githubusercontent.com` `base_url`, which
then read private repository files with the App's installation token; the
server credential is never sent to raw.githubusercontent.com). The
private key is write-only; responses carry `private_key_fingerprint` instead.
Each replica revalidates a cached app's `updated_at` every 5s, so an update or
delete applies on every replica within 5s without a restart; an app still
referenced by a remote cannot be deleted (`409`). `api_base_url` defaults to
`https://api.github.com`; GHES hosts must be listed in `GITHUB_APP_API_HOSTS`. Precedence per remote: `github_app` > remote `username`/`password` >
server credential > anonymous.

A `github_rpm`, `github_deb` or `github_alpine` remote with `github_app`
records its repo's visibility on each sync. For a private repo it reads release
assets through the asset API (`/releases/assets/{id}`) and serves and caches
package downloads itself: an unknown package is a `404`, and one whose asset id
is not yet recorded is a `503` with `Retry-After`. A public repo keeps
redirecting downloads to `releases_remote`; when a public repo turns private,
the next sync evicts everything the remote cached before recording it.

```hcl
resource "artifactapi_github_app" "ci" {
  name            = "ci"
  app_id          = 123456
  installation_id = 7654321
  private_key     = file("github-app.pem")
}

resource "artifactapi_remote_github_rpm" "acme-tools" {
  name            = "acme-tools"
  base_url        = "https://api.github.com/repos/acme/tools"
  releases_remote = "github"
  github_app      = artifactapi_github_app.ci.name
}
```

##### Creating an app from the UI

1. Open **GitHub Apps** in the UI and enter a name.
   - Optional: an org owner (default: your personal account).
   - Optional: a GHES host listed in `GITHUB_APP_API_HOSTS`.
2. Confirm the pre-filled app on GitHub.
3. Install the app on GitHub and pick the repositories.
4. Reference the app from Terraform with the data source:

   ```hcl
   data "artifactapi_github_app" "ci" {
     name = "ci"
   }

   # in a remote:
   github_app = data.artifactapi_github_app.ci.name
   ```

- The app gets read-only `contents` and `metadata`, and no webhook.
- artifactapi exchanges the manifest code itself and stores the app id,
  private key and installation id. The key never reaches the browser.
- An app that was created but never installed shows an **Install** button,
  which issues a fresh install link
  (`POST /api/v2/github-apps/{name}/install-url`).

##### Private key encryption

`GITHUB_APP_KEY_ENCRYPTION` selects how stored app private keys are written:
`static` uses AES-256-GCM (random nonce, app name as AAD) under
`GITHUB_APP_KEY_ENCRYPTION_KEY`; `transit` uses Vault transit via Kubernetes
auth, with the app name as the key-derivation context. Values are stored as
`enc:v1:<mode>:…`; unprefixed values are legacy plaintext. Every configured
cipher can decrypt, only the selected one encrypts, and with encryption on an
unprefixed value is never accepted as a key except by the startup seal.

At startup, under an advisory lock, every key not stored in the selected mode
(legacy plaintext or the other cipher) is re-sealed in place, then every key is
decrypted into the credential cache; any failure names the app and stops the
server.

- Rollout: run every replica on this version with `none` before enabling
  encryption, so no older replica reads a sealed key.
- Re-key (static ↔ transit): keep the old cipher's config, set
  `GITHUB_APP_KEY_ENCRYPTION` to the new mode, restart; once all rows carry the
  new prefix, remove the old config.
- Rollback to `none` is not supported once any key is sealed: startup fails
  rather than write plaintext back.

Transit needs a key created with `derived=true`, a policy granting `update` on
`<mount>/encrypt/<key>` and `<mount>/decrypt/<key>`, and a Kubernetes auth role
bound to the artifactapi service account with that policy. `VAULT_ADDR` must be
https unless `VAULT_ALLOW_INSECURE_HTTP=true`; redirects are not followed.

In transit mode `/api/v2/health` reports `vault`. By default it calls the
unauthenticated `GET /v1/sys/health` (not billed): 200, 429 (standby), 472 (DR
secondary) and 473 (performance standby) are `ok`; sealed (503), uninitialized
(501), any other status or a network error is `error`.
`VAULT_HEALTH_TRANSIT_PROBE=true` replaces that check with a transit encrypt,
which also proves auth and policy but is a billed operation on Vault Enterprise.
Each replica checks at most once per `VAULT_HEALTH_INTERVAL` (5s timeout) and
serves the cached result in between.

### Upstream credentials from Vault

A remote's `vault_credentials_path` names a Vault secret (the logical path
after `/v1/`, e.g. `kv/data/artifactapi/dockerhub` for KV v2) whose `username`
and `password` fields replace the remote's upstream username/password. Any
remote that authenticates upstream with basic auth uses them; docker remotes
also send them to the registry's token endpoint, so a Docker Hub username +
access token gets authenticated rate limits. It needs `VAULT_ADDR` and
`VAULT_K8S_ROLE` (plus the other `VAULT_K8S_*`/`VAULT_CACERT` settings) and a
policy granting `read` on the path, and cannot be combined with `github_app`.
Paths under `sys/`, `auth/`, `identity/` and `cubbyhole/` and KV v2
`metadata` paths are rejected; beyond that, the app's Vault policy is the only
boundary on which secrets a remote can send upstream, so grant it only the
credential secrets.

Secrets are cached per replica for 5 minutes. A failed Vault read is retried at
most once a minute per path, reusing the last good copy meanwhile (or failing
with `502` if there is none). An upstream `401` drops the cached copy, at most
once a minute, so a rotated secret is picked up on the next request.

## Terraform

Remotes and virtuals are managed by Terraform. Each package type has its own resource; see `docs/<type>/` for examples.

Provider: [terraform-provider-artifactapi](https://git.example.com/example/terraform-provider-artifactapi)

## Access Control

| Field | Default | Behaviour |
|---|---|---|
| `patterns` | empty (proxy all) | If set, only matching paths are proxied. Acts as allowlist. |
| `blocklist` | empty | Matching paths always denied. Checked first. |
| `mutable_patterns` | empty | Override: force paths to mutable TTL. |
| `immutable_patterns` | empty | Override: force paths to immutable TTL. |

No patterns + no blocklist = open proxy. Provider handles mutability classification automatically.

## API

### Proxy (v1)

```
GET /api/v1/remote/{name}/{path}     Proxy/cache artifact
GET /api/v1/virtual/{name}/{path}    Virtual repo (merged index)
PUT /api/v1/local/{name}/{package}   npm publish (local npm repos)
POST/DELETE /api/v1/local/{name}/api/v1/gems[/yank]   gem push / yank (local gems repos)
GET /v2/{name}/{path}                Docker Registry v2
```

### Management (v2)

```
GET/POST        /api/v2/remotes              List / create remotes
GET/PUT/DELETE  /api/v2/remotes/{name}       Read / update / delete remote
GET/DELETE      /api/v2/remotes/{name}/objects  Browse / evict cached objects
GET             /api/v2/stats                Overview stats
GET             /api/v2/health               Service health
POST            /api/v2/probe                Test a remote (fetch without streaming to client)
GET/PUT/PATCH/DELETE /api/v2/settings        Read / replace / merge / reset global settings
GET             /api/v2/github-apps          List GitHub Apps
GET/PUT/DELETE  /api/v2/github-apps/{name}   Read / create-or-replace / delete a GitHub App
POST            /api/v2/github-apps/manifest[/convert|/installed]  GitHub App Manifest create flow (UI)
POST            /api/v2/github-apps/{name}/install-url  Issue an install link for an uninstalled app
GET             /api/v2/events               SSE event stream
```

`/api/v2/settings` is a singleton of global settings, each a nullable override
of an env default: `s3_health_up_threshold`, `s3_health_down_threshold`,
`s3_health_interval_ms`, `s3_health_timeout_ms` (`S3_HEALTH_*`),
`vault_health_transit_probe` (bool, `VAULT_HEALTH_TRANSIT_PROBE`) and
`vault_health_interval_ms` (`VAULT_HEALTH_INTERVAL`). `PUT`
replaces every override (an omitted or `null` field reverts to its default);
`PATCH` is a merge patch (a value sets its field, `null` reverts it to its
default, an absent field is kept); `DELETE` clears all. Thresholds must be
1–100, `s3_health_interval_ms` 500–3600000 and `s3_health_timeout_ms` at least
100 and below the interval, `vault_health_interval_ms` 1000–3600000; the env defaults must satisfy the same
bounds in whole milliseconds or startup fails. Out-of-range values, unknown
fields and trailing data after the JSON body are rejected with 400. Every response carries the effective values as top-level
fields, the stored overrides under `overrides` (every key present, `null` when
unset), and `valid` plus, when false, `error`: a changed env default can make
stored overrides invalid, and the probe then keeps its last valid settings. The S3 health probe
re-reads them every tick; the Vault health check re-reads them at most once a second.

## Architecture

```
PostgreSQL  ─── config (remotes, virtuals), artifact metadata, access log
Redis       ─── TTL keys, fetch locks, circuit breaker state
S3/MinIO    ─── content-addressable blob storage (blobs/sha256/{hash})
```

S3 client supports MinIO, Ceph RGW, and AWS S3 (via minio-go).

### Schema migrations

The SQL schema lives in `migrations/` as numbered `.sql` files, embedded into
the binary and applied at startup before the server listens, so there is no
mirrored copy of the schema in the deployment to drift out of sync.

The runner is [`golib/pg`](https://github.com/IUCLabs/golib)'s `pg.NewMigrated`
— artifactapi owns the SQL, the shared library owns the mechanics.

Each start takes `pg_advisory_lock` on a fixed key (FNV-1a/64 of the lock name
`artifactapi-migrations`), creates `schema_migrations` (`version`, `applied_at`)
if missing, and applies every embedded file whose filename is not yet recorded —
in lexical (version) order, each file's SQL and its tracking row in one
transaction — then unlocks. Replicas starting together queue on the lock and
then find nothing to do.

A file absent from `schema_migrations` is re-run even when the database already
has the schema, which is how a database migrated by the old untracked inline DDL
picks `0001_init.sql` up: the statements are `IF NOT EXISTS`-guarded, so the
re-run is a no-op that only lands the tracking row. New migrations must stay
additive and idempotent for the same reason; a test enforces it.

## Metrics

`/metrics` is served on its own listener (`METRICS_ADDR`, default `:9090`), not on the public router. It carries the Go runtime (`go_*`) and process (`process_*`) collectors plus the series below. Labels are bounded: `route` is the chi route pattern (unmatched requests share `unmatched`), never a raw path, file, image, user or token.

| Metric | Type | Labels |
|---|---|---|
| `artifactapi_http_requests_total` | counter | `route`, `method`, `code_class` |
| `artifactapi_http_request_duration_seconds` | histogram | `route`, `method` |
| `artifactapi_http_response_bytes_total` | counter | `route` |
| `artifactapi_http_requests_in_flight` | gauge | |
| `artifactapi_cache_results_total` | counter | `remote`, `package_type`, `mutability` (`mutable`, `immutable`), `result` (`hit`, `coalesced`, `revalidated`, `stale`, `miss`, `denied`, `notfound`, `pending`, `client_error`, `circuit_open`, `canceled`, `error`) |
| `artifactapi_served_bytes_total` | counter | `remote`, `package_type`, `mutability`, `source` (`cache`, `upstream`, `local`, `virtual`, `synthesized`) |
| `artifactapi_artifact_size_bytes` | histogram | `package_type`, `mutability`, `source`; buckets 1KiB, 16KiB, 256KiB, 1MiB, 4MiB, 16MiB, 64MiB, 256MiB, 1GiB, 4GiB, 16GiB |
| `artifactapi_upstream_requests_total` | counter | `remote`, `code` (`2xx`, `3xx`, `401`, `403`, `404`, `429`, `4xx`, `5xx`) |
| `artifactapi_upstream_request_duration_seconds` | histogram | `remote` |
| `artifactapi_upstream_errors_total` | counter | `remote`, `kind` (`timeout`, `dns`, `connection_refused`, `connection_reset`, `connection`, `tls`, `other`) |
| `artifactapi_github_rate_limit_remaining` | gauge | `credential` (`app/<name>`, `server`, `anonymous`); remotes using their own username/password are not recorded |
| `artifactapi_github_sync_scans_total` | counter | `syncer`, `remote`, `result` (`changed`, `unchanged`, `error`) |
| `artifactapi_github_sync_scan_duration_seconds` | histogram | `syncer` |
| `artifactapi_github_sync_last_success_timestamp_seconds` | gauge | `syncer`, `remote` |
| `artifactapi_github_app_token_mints_total` | counter | `app` (`app/<name>`, `server`), `result` (`success`, `failure`) |
| `artifactapi_s3_operation_duration_seconds` | histogram | `op` (`get`, `put`, `head`, `delete`) |
| `artifactapi_s3_operation_errors_total` | counter | `op` |
| `artifactapi_stored_objects` | gauge | `remote` |
| `artifactapi_stored_bytes` | gauge | `remote` |
| `artifactapi_db_pool_acquired_connections` | gauge | |
| `artifactapi_db_pool_idle_connections` | gauge | |
| `artifactapi_db_pool_constructing_connections` | gauge | |
| `artifactapi_db_pool_total_connections` | gauge | |
| `artifactapi_db_pool_max_connections` | gauge | |
| `artifactapi_db_pool_acquires_total` | counter | |
| `artifactapi_db_pool_acquire_duration_seconds_total` | counter | |
| `artifactapi_db_pool_canceled_acquires_total` | counter | |
| `artifactapi_db_pool_empty_acquires_total` | counter | |
| `artifactapi_redis_errors_total` | counter | `command` |
| `artifactapi_vault_operation_duration_seconds` | histogram | `op` (`encrypt`, `decrypt`, `login`, `health`) |
| `artifactapi_vault_operation_errors_total` | counter | `op` |
| `artifactapi_auth_tokens_accepted_total` | counter | |
| `artifactapi_auth_tokens_rejected_total` | counter | `reason` (`missing`, `invalid`, `audience`, `no_sub`, `issuer_unavailable`) |
| `artifactapi_docker_manifest_pushes_total` | counter | `remote` |
| `artifactapi_docker_blob_uploads_total` | counter | `remote` |

`package_type` is the repo's package type and `mutability` the path's cache classification (the one that picks its TTL). The `remote` label names the remote, local or virtual repo.

- **Cache results** count every remote proxy `GET` and `HEAD` once, including member fetches a virtual makes on a client's behalf: a `HEAD` answered from stored metadata is a `hit`, one sent upstream a `miss`. `denied` is a path refused by an access rule or quarantine; `notfound` an upstream `404`/`410` (including virtual member probes for a path that member lacks); `pending` a resolver-backed download whose upstream is not known yet (served as `503`); `client_error` any other upstream `4xx`; `circuit_open` a fetch refused because the remote's breaker is open; `canceled` a fetch whose client went away; `error` an upstream `5xx`, transport failure or internal failure (lock, quarantine lookup). Go checksum database (`sumdb/`) requests count once under the goproxy remote that serves them, also through a virtual: uncached ones (`latest`, lookups, partial tiles) by their upstream status, `supported` (answered locally) as a `miss`, and an unknown sumdb path as `notfound`. Local, virtual and synthesized responses and admin probes are not cache lookups and are not counted.
- **Served bytes and artifact size** count `200` `GET` response bodies as written to the client, after any serve-time rewrite; `HEAD`, redirects and errors are never counted. `source` is `cache` or `upstream` for remote proxy responses, `local` for local repos (files, docker blobs/manifests/tag lists, generated indexes), `virtual` for virtual responses, and `synthesized` for bodies a remote builds itself (`github_*` repodata/indexes, cargo `config.json`; always `mutable`). Redirected downloads (`github_*` packages, vcs branch archives, virtual members) count at the redirect target. Go checksum database (`sumdb/`) bodies count once under the goproxy remote that serves them, also when requested through a virtual: full tiles as `cache`/`upstream`, everything else (`latest`, lookups, partial tiles, `supported`) as `upstream` `mutable`. Artifact size observes once per completed response for an artifact file only: a path the provider classifies immutable (packages, archives, crates, charts), narrowed to blobs for docker, `.gem` files for gems, module zips for goproxy, `.nupkg`/`.snupkg` for nuget, `.whl`/`.tar.gz`/`.zip`/`.egg` for pypi, provider `.zip` files for terraform and `.tgz` charts for helm, and widened to every vcs archive. Index and metadata bodies (repodata, apt indexes, packuments, simple indexes, tag lists, manifests, virtual merges, synthesized bodies, checksum database tiles and records) count in served bytes only, as do aborted transfers. A virtual body is merged across members, so its `mutability` is the provider's verdict for the path; no member's patterns apply.
- **Upstream** series count every upstream round trip, including GitHub syncer calls; a round trip canceled by its client is not counted. GitHub syncer scans count under `syncer` `github_rpm`, `github_deb` or `github_alpine`.
- `get` S3 latency is the time to object metadata; not-found is a miss, not an error. Redis errors exclude nil replies. A call canceled by its client is not an S3 or Redis error.
- `stored_*` gauges are refreshed from the database about every 15 minutes, never per scrape, and only one replica (the holder of a database advisory lock) exports them; sum them across pods without double counting. If the leader's node is lost, its pooled session can keep the lock, and no replica exports the gauges, until TCP keepalive drops it (about two hours by default). Every configured remote and local repo has a series, `0` when empty; they cover cached artifacts of remotes and files of local repos, each under the repo name; `stored_bytes` sums the distinct blobs a repo references, so a blob shared across repos counts under each.
- `app/<name>` series are dropped when the GitHub App is deleted and again on the next refresh (about every 15 minutes), which catches a token mint or GitHub call still in flight at deletion.
- Series labelled with a remote are dropped when it is deleted and again on the next refresh (about every 15 minutes); a request still in flight at deletion can recreate them until then.

## Environment Variables

| Variable | Default | Description |
|---|---|---|
| `LISTEN_ADDR` | `:8000` | Server listen address |
| `METRICS_ADDR` | `:9090` | Separate listener serving Prometheus `/metrics`; empty disables it. See [Metrics](#metrics) |
| `DBHOST` | `localhost` | PostgreSQL host |
| `DBPORT` | `5432` | PostgreSQL port |
| `DBUSER` | `artifacts` | PostgreSQL user |
| `DBPASS` | | PostgreSQL password |
| `DBNAME` | `artifacts` | PostgreSQL database |
| `DBSSL` | `disable` | PostgreSQL `sslmode` |
| `REDIS_URL` | `redis://localhost:6379` | Redis URL |
| `MINIO_ENDPOINT` | `localhost:9000` | S3 endpoint |
| `MINIO_ACCESS_KEY` | | S3 access key |
| `MINIO_SECRET_KEY` | | S3 secret key |
| `MINIO_BUCKET` | `artifacts` | S3 bucket |
| `MINIO_SECURE` | `false` | Use HTTPS for S3 |
| `MINIO_REGION` | | S3 region (AWS) |
| `S3_HEALTH_INTERVAL` | `3s` | Object store health probe interval, `500ms`–`1h`. The `S3_HEALTH_*` values are defaults, overridable at runtime via `/api/v2/settings`. The settled state is shared via Redis (`s3:health`, TTL 3× interval); while it is `down`, misses stream from upstream uncached |
| `S3_HEALTH_TIMEOUT` | `1.5s` | Timeout of each health probe, at least `100ms` and shorter than `S3_HEALTH_INTERVAL` |
| `S3_HEALTH_UP_THRESHOLD` | `3` | Consecutive passing probes before the store is marked up (1–100) |
| `S3_HEALTH_DOWN_THRESHOLD` | `3` | Consecutive failing probes before the store is marked down (1–100) |
| `GITHUB_SYNC_RATE` | `1` | `github_rpm` syncer global GitHub request rate (req/s), shared across all remotes. `1`/s = 3600/hr, under an authenticated token's ~5000/hr; unauthenticated (~60/hr) relies on ETag/304 |
| `GITHUB_SYNC_BURST` | `5` | Token-bucket burst for the shared limiter |
| `GITHUB_SYNC_WORKERS` | `3` | Concurrent `github_rpm` scan workers |
| `GITHUB_SYNC_POLL_INTERVAL` | `60` | Base scheduler tick in seconds; per-remote cadence is its `sync_interval` (phase-spread), else `mutable_ttl`, enforced by the DB lease |
| `GITHUB_TOKEN` | | Server-level GitHub PAT (fine-grained or classic), sent as `Authorization: Bearer`. Applies to every GitHub request; per-remote creds override it. See [GitHub authentication](#github-authentication) |
| `GITHUB_APP_ID` | | GitHub App id (App auth mode; mutually exclusive with `GITHUB_TOKEN`) |
| `GITHUB_APP_INSTALLATION_ID` | | GitHub App installation id |
| `GITHUB_APP_PRIVATE_KEY` | | GitHub App private key, inline PEM |
| `GITHUB_APP_PRIVATE_KEY_PATH` | | GitHub App private key, file path (alternative to inline PEM) |
| `GITHUB_APP_API_HOSTS` | | Comma-separated GHES hosts an API-managed GitHub App's `api_base_url` may use besides `api.github.com` (default port only). Each entry is a bare hostname (default port only) or `host:port`; schemes, paths and trailing dots fail startup. Other hosts are rejected with `400` on PUT and refused for stored apps |
| `GITHUB_APP_KEY_ENCRYPTION` | `none` | Encryption at rest for API-managed GitHub App private keys: `none`, `static` or `transit`. Invalid or partial config fails startup. See [Private key encryption](#private-key-encryption) |
| `GITHUB_APP_KEY_ENCRYPTION_KEY` | | Static key: base64 of exactly 32 bytes. Required for `static`; decrypt-only under `transit` |
| `VAULT_ADDR` | | Vault address for `transit` mode and `vault_credentials_path` |
| `VAULT_K8S_ROLE` | | Vault Kubernetes auth role for `transit` mode (required) and `vault_credentials_path` |
| `VAULT_K8S_MOUNT` | `kubernetes` | `transit` mode: Kubernetes auth mount |
| `VAULT_K8S_TOKEN_PATH` | `/var/run/secrets/kubernetes.io/serviceaccount/token` | `transit` mode: service account JWT, re-read on every login |
| `VAULT_TRANSIT_MOUNT` | `transit` | `transit` mode: transit engine mount |
| `VAULT_TRANSIT_KEY` | | `transit` mode: derived transit key name (required). Set under `static` to decrypt transit rows |
| `VAULT_CACERT` | | `transit` mode: CA bundle for Vault TLS |
| `VAULT_ALLOW_INSECURE_HTTP` | `false` | `transit` mode: allow an `http://` `VAULT_ADDR` |
| `VAULT_HEALTH_TRANSIT_PROBE` | `false` | `transit` mode: health-check Vault with a billed transit encrypt instead of `sys/health`. Overridable via `/api/v2/settings` |
| `VAULT_HEALTH_INTERVAL` | `60s` | `transit` mode: Vault health check interval, `1s`–`1h`, cached in between. Overridable via `/api/v2/settings` |
| `ARTIFACTAPI_OIDC_ISSUER` | | OIDC issuer URL (e.g. Vault `https://vault.example.com/v1/identity/oidc`). When set, `POST /api/v2/remotes`, `POST /api/v2/virtuals`, `PUT`/`DELETE` on `/api/v2/{remotes,virtuals}/{name}` `PUT`/`PATCH`/`DELETE /api/v2/settings` and `PUT`/`DELETE /api/v2/github-apps/{name}` require a token verified against the issuer's JWKS. Unset = no auth. See [docs/common/auth.md](docs/common/auth.md) |
| `ARTIFACTAPI_OIDC_AUDIENCE` | | Comma-separated allowed `aud` values (e.g. the Vault OIDC role's client_id). Required when `ARTIFACTAPI_OIDC_ISSUER` is set |
| `ARTIFACTAPI_AUTH_UPLOADS` | `false` | Also require a token for every local repo write: file uploads/deletes, object evictions, `/api/v1/local` publishes and `/v2` push. Requires `ARTIFACTAPI_OIDC_ISSUER` |
| `SHUTDOWN_DRAIN_DELAY` | `10s` | After `SIGTERM`/`SIGINT`, keep serving with `/ready` returning 503 for this long so endpoints and proxies stop routing here. Go duration or whole seconds; `0` skips the drain. See [Graceful shutdown](#graceful-shutdown) |
| `SHUTDOWN_TIMEOUT` | `15s` | Then close the listener and wait up to this long for in-flight requests (e.g. long downloads) before cutting them. Go duration or whole seconds, greater than zero |

### Graceful shutdown

`GET /health` is liveness and always returns 200 while the process runs. `GET /ready` is readiness: 200 normally, 503 once shutdown starts. On the first `SIGTERM` or `SIGINT` the server flips `/ready` to 503, answers with `Connection: close`, and keeps serving for `SHUTDOWN_DRAIN_DELAY`. It then stops accepting connections and waits up to `SHUTDOWN_TIMEOUT` for in-flight requests, cutting any still open, before stopping the metrics listener and background workers and closing the database and Redis connections, which together get at most 3s. A second signal exits immediately. On Kubernetes point the readiness probe at `/ready` and set `terminationGracePeriodSeconds` to at least `SHUTDOWN_DRAIN_DELAY` + `SHUTDOWN_TIMEOUT` + 3s, or the kubelet's `SIGKILL` cuts the drain short; the defaults (28s) fit the default 30s grace period.

## Development

```bash
make build       # Build binary
make test        # Unit tests (CI adds -tags=requirecontainers: fail, not skip, when Docker is absent)
make e2e         # E2E tests (needs Docker; E2E_IMAGE_REGISTRY overrides the docker.io prefix for Docker Hub images)
make lint        # golangci-lint + go vet
make fmt         # gofmt + goimports
```

### TUI

```bash
./bin/artifactapi tui --endpoint http://localhost:8000
```
