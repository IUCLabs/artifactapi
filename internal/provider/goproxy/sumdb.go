package goproxy

import (
	"context"
	"net/http"
	"regexp"
	"strings"

	"golang.org/x/mod/module"
	"golang.org/x/mod/semver"

	"github.com/IUCLabs/artifactapi/internal/provider"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

// SumDBName is the only checksum database proxied; others 404 so the go
// command falls back to contacting them directly.
const SumDBName = "sum.golang.org"

// SumDBUpstream is the checksum database origin; a var so tests can stub it.
var SumDBUpstream = "https://sum.golang.org"

const sumdbPrefix = "sumdb/"

type SumDBKind int

const (
	SumDBNone SumDBKind = iota
	SumDBNotFound
	SumDBSupported
	SumDBCacheable
	SumDBPassthrough
)

var sumdbTile = regexp.MustCompile(`^tile/8/(?:data|\d+)/(?:x\d{3}/)*\d{3}(\.p/\d+)?$`)

// ParseSumDB classifies a goproxy path under sumdb/; SumDBNone means the path
// is not a sumdb request at all.
func ParseSumDB(path string) SumDBKind {
	rest, ok := strings.CutPrefix(path, sumdbPrefix)
	if !ok {
		return SumDBNone
	}
	rest, ok = strings.CutPrefix(rest, SumDBName+"/")
	if !ok {
		return SumDBNotFound
	}
	switch {
	case rest == "supported":
		return SumDBSupported
	case rest == "latest", validLookup(rest):
		return SumDBPassthrough
	}
	if m := sumdbTile.FindStringSubmatch(rest); m != nil {
		if m[1] != "" {
			return SumDBPassthrough
		}
		return SumDBCacheable
	}
	return SumDBNotFound
}

func validLookup(rest string) bool {
	modVer, ok := strings.CutPrefix(rest, "lookup/")
	if !ok {
		return false
	}
	mod, ver, ok := strings.Cut(modVer, "@")
	if !ok {
		return false
	}
	if _, err := module.UnescapePath(mod); err != nil {
		return false
	}
	v, err := module.UnescapeVersion(ver)
	return err == nil && semver.IsValid(v) && module.CanonicalVersion(v) == v
}

// SumDBRemote derives the remote used for sumdb fetches: it keeps the
// remote's name (so cached tiles list under it) and upstream timeouts, but
// none of its module-specific rules and its own circuit breaker.
func SumDBRemote(remote models.Remote) models.Remote {
	return models.Remote{
		Name:                          remote.Name,
		BreakerKey:                    remote.Name + "#sumdb",
		PackageType:                   remote.PackageType,
		RepoType:                      remote.RepoType,
		BaseURL:                       SumDBUpstream,
		StaleOnError:                  remote.StaleOnError,
		UpstreamDialTimeout:           remote.UpstreamDialTimeout,
		UpstreamTLSTimeout:            remote.UpstreamTLSTimeout,
		UpstreamResponseHeaderTimeout: remote.UpstreamResponseHeaderTimeout,
	}
}

// SumDBProvider maps sumdb/<name>/<rest> onto the checksum database and sends
// no credentials; only full tiles are immutable.
type SumDBProvider struct{}

var (
	_ provider.Provider           = SumDBProvider{}
	_ provider.ArtifactClassifier = SumDBProvider{}
)

func (SumDBProvider) Type() models.PackageType { return models.PackageGoProxy }

func (SumDBProvider) Classify(path string) provider.Mutability {
	if ParseSumDB(path) == SumDBCacheable {
		return provider.Immutable
	}
	return provider.Mutable
}

// IsArtifact is false: tiles are checksum-database records, not module artifacts.
func (SumDBProvider) IsArtifact(string) bool { return false }

func (SumDBProvider) ContentType(string) string { return "text/plain; charset=utf-8" }

func (SumDBProvider) UpstreamURL(remote models.Remote, path string) string {
	rest := strings.TrimPrefix(path, sumdbPrefix+SumDBName+"/")
	return strings.TrimRight(remote.BaseURL, "/") + "/" + rest
}

func (SumDBProvider) AuthHeaders(context.Context, models.Remote) (http.Header, error) {
	return http.Header{}, nil
}
