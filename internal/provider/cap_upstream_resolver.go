package provider

import (
	"context"
	"errors"

	"github.com/IUCLabs/artifactapi/pkg/models"
)

// UpstreamResolver maps a request a RemoteServer declined onto the upstream the
// proxy engine fetches it from, using metadata the provider stored during sync.
// ok is false for paths it leaves to the provider's UpstreamURL mapping.
type UpstreamResolver interface {
	ResolveUpstream(ctx context.Context, remote models.Remote, path string, store RemoteMetadataStore) (up Upstream, ok bool, err error)
}

// Upstream is a resolved upstream fetch. Accept, when set, replaces the
// client's Accept header on the upstream request.
type Upstream struct {
	URL    string
	Accept string
}

// ErrUpstreamNotFound means the resolver owns the path but has no record of it.
var ErrUpstreamNotFound = errors.New("upstream not found")

// UpstreamAccepter pins the Accept header the proxy engine sends upstream for
// path, overriding the client's. An empty result keeps the client's.
type UpstreamAccepter interface {
	UpstreamAccept(path string) string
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
