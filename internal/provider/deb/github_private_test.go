package deb

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/IUCLabs/artifactapi/internal/githubauth/githubauthtest"
	"github.com/IUCLabs/artifactapi/internal/provider"
	"github.com/IUCLabs/artifactapi/internal/testsupport"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

const privateDeb = "demo_1.2-3_amd64.deb"

func TestGitHubPrivateAssetSyncAndResolve(t *testing.T) {
	for _, redirect := range []bool{false, true} {
		githubauthtest.InstallApp(t, "ci", "ghs_app")
		body := testsupport.MinimalDeb("demo", "1.2-3", "amd64")
		g := testsupport.NewPrivateGitHub(t, "ghs_app", redirect, map[string][]byte{privateDeb: body})
		remote := models.Remote{Name: "acme-deb", PackageType: models.PackageGitHubDeb, BaseURL: g.BaseURL(), ReleasesRemote: "github", GitHubApp: "ci", MutableTTL: 3600}
		p := newTestProvider()
		store := newFakeStore()

		if err := p.scan(context.Background(), remote, store); err != nil {
			t.Fatalf("redirect=%v: scan: %v", redirect, err)
		}
		path := g.DownloadPath(privateDeb)
		row, ok := store.rows[path]
		if !ok || row.Name != "demo" || row.AssetID != g.AssetID(privateDeb) {
			t.Fatalf("redirect=%v: row = %+v", redirect, row)
		}
		h, err := p.computeSHA256(context.Background(), remote, provider.GitHubAssetAPIURL(remote, row.AssetID))
		sum := sha256.Sum256(body)
		if err != nil || h != hex.EncodeToString(sum[:]) {
			t.Fatalf("redirect=%v: computeSHA256 = %q, %v", redirect, h, err)
		}
		asset, presigned, browser := g.Hits()
		if asset == 0 || browser != 0 || (presigned > 0) != redirect {
			t.Errorf("redirect=%v: hits asset=%d presigned=%d browser=%d", redirect, asset, presigned, browser)
		}

		p.lastScan[remote.Name] = time.Now()
		rec := httptest.NewRecorder()
		if p.ServeRemote(rec, httptest.NewRequest(http.MethodGet, "/x", nil), remote, path, "https://x", store) {
			t.Fatalf("app remote .deb must fall through to the proxy, got %d", rec.Code)
		}
		up, ok, err := p.ResolveUpstream(context.Background(), remote, "./"+path, "https://x", store)
		if err != nil || !ok || up.URL != provider.GitHubAssetAPIURL(remote, g.AssetID(privateDeb)) || up.Accept != "application/octet-stream" {
			t.Fatalf("ResolveUpstream = %+v, %v, %v", up, ok, err)
		}
		const legacy = "acme/tools/releases/download/v1/legacy.deb"
		if up, ok, err := p.ResolveUpstream(context.Background(), remote, legacy, "https://x", store); err != nil || !ok || up.Redirect != "https://x/api/v1/remote/github/"+legacy {
			t.Errorf("no asset id: ResolveUpstream = %+v, %v, %v; want redirect", up, ok, err)
		}
	}
}

func TestGitHubPublicRemoteDoesNotResolve(t *testing.T) {
	fx := newGitHubFixture(t, true)
	p := newTestProvider()
	if _, ok, err := p.ResolveUpstream(context.Background(), fx.remote(), demoPath, "https://x", newFakeStore()); ok || err != nil {
		t.Fatalf("remote without github_app must not resolve: ok=%v err=%v", ok, err)
	}
}
