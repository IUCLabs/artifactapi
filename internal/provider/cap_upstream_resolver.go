package provider

import (
	"context"
	"errors"

	"github.com/IUCLabs/artifactapi/pkg/models"
)

// UpstreamResolver maps a request a RemoteServer declined onto the upstream the
// proxy engine fetches it from, using metadata the provider stored during sync.
// UpstreamPath is a cheap ownership check that returns the path an owned
// request is cached under; paths it does not own are left to the provider's
// UpstreamURL mapping. The proxy resolves owned paths only on a cache miss.
type UpstreamResolver interface {
	UpstreamPath(remote models.Remote, path string) (cachePath string, ok bool)
	ResolveUpstream(ctx context.Context, remote models.Remote, path, proxyBaseURL string, store RemoteMetadataStore) (Upstream, error)
}

// Upstream is a resolved upstream fetch. Accept, when set, replaces the
// client's Accept header on the upstream request. Redirect, when set, answers
// the request with a 302 there instead of fetching. Size, when known, answers
// a HEAD without asking upstream.
type Upstream struct {
	URL      string
	Accept   string
	Redirect string
	Size     int64
}

// ErrUpstreamNotFound means the resolver owns the path but has no record of it.
var ErrUpstreamNotFound = errors.New("upstream not found")

// ErrUpstreamPending means the resolver knows the path but cannot fetch it
// until the next sync completes its record; the client should retry.
var ErrUpstreamPending = errors.New("upstream not yet resolvable")

// UpstreamAccepter pins the Accept header the proxy engine sends upstream for
// path, overriding the client's. An empty result keeps the client's.
type UpstreamAccepter interface {
	UpstreamAccept(path string) string
}

// UpstreamSizer reports the upstream size of path from stored metadata, 0 when
// unknown.
type UpstreamSizer interface {
	UpstreamSize(path string) int64
}

// WithUpstream returns prov fetching from up instead of its UpstreamURL.
func WithUpstream(prov Provider, up Upstream) Provider {
	return resolvedProvider{Provider: prov, up: up}
}

type resolvedProvider struct {
	Provider
	up Upstream
}

func (r resolvedProvider) UpstreamURL(models.Remote, string) string { return r.up.URL }

func (r resolvedProvider) UpstreamAccept(string) string { return r.up.Accept }

func (r resolvedProvider) UpstreamSize(string) int64 { return r.up.Size }
