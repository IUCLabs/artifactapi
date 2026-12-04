package v1

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/IUCLabs/artifactapi/internal/provider"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

type decliningResolver struct {
	provider.Provider
	resolves int
}

func (*decliningResolver) UpstreamPath(_ models.Remote, path string) (string, bool) {
	return path, false
}

func (d *decliningResolver) ResolveUpstream(context.Context, models.Remote, string, string, provider.RemoteMetadataStore) (provider.Upstream, error) {
	d.resolves++
	return provider.Upstream{}, nil
}

func TestResolveUpstreamDeclinedPathSkipsCache(t *testing.T) {
	h := &ProxyHandler{}
	prov := &decliningResolver{}
	remote := &models.Remote{Name: "gh", PackageType: models.PackageGitHubRPM, GitHubApp: "ci", GitHubPrivate: true, Patterns: []string{"*.rpm"}}
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		w := httptest.NewRecorder()
		gotRemote, gotProv, path, ok := h.resolveUpstream(w, httptest.NewRequest(method, "/x", nil), remote, prov, "a/b.txt")
		if !ok || gotRemote != remote || gotProv != prov || path != "a/b.txt" {
			t.Fatalf("%s: declined path must pass through unchanged: ok=%v remote=%p path=%q", method, ok, gotRemote, path)
		}
		if len(gotRemote.Patterns) != 1 {
			t.Fatalf("%s: declined path must keep remote patterns", method)
		}
	}
	if prov.resolves != 0 {
		t.Errorf("declined path resolved %d times", prov.resolves)
	}
}
