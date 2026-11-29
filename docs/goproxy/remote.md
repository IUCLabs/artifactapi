# `goproxy` remote

Shared classification, TTL and eviction rules: [caching](../common/caching.md).

| Type | Mutable (auto-detected) | Immutable (auto-detected) |
|---|---|---|
| `goproxy` | `@v/list`, `@latest` | `.info`, `.mod`, `.zip` |

## Checksum database

A goproxy remote also proxies the `sum.golang.org` checksum database, so the
go command verifies modules with the default `GOSUMDB` and no direct egress to
`sum.golang.org`:

- `sumdb/sum.golang.org/supported` answers `200`; any other sumdb name answers
  `404`, so the go command contacts that database directly.
- `lookup/...`, `latest` and partial tiles (`.p/<W>`) pass through uncached.
- Full tiles are immutable and cached forever.
- Requests use the remote's upstream timeouts but none of its credentials,
  patterns or quarantine; the remote's `base_url` is not involved.

```sh
export GOPROXY=https://artifactapi.example.com/api/v1/remote/<name>
go mod download golang.org/x/text@latest
```
