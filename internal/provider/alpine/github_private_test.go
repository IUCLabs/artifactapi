package alpine

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/IUCLabs/artifactapi/internal/githubauth/githubauthtest"
	"github.com/IUCLabs/artifactapi/internal/provider"
	"github.com/IUCLabs/artifactapi/internal/testsupport"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

const privateApk = "demo-1.2.3-r0.apk"

func TestGitHubPrivateAssetSyncAndResolve(t *testing.T) {
	for _, redirect := range []bool{false, true} {
		githubauthtest.InstallApp(t, "ci", "ghs_app")
		g := testsupport.NewPrivateGitHub(t, "ghs_app", redirect, map[string][]byte{privateApk: testsupport.MinimalApk("demo", "1.2.3-r0", "x86_64")})
		remote := models.Remote{Name: "acme-apk", PackageType: models.PackageGitHubAlpine, BaseURL: g.BaseURL(), ReleasesRemote: "github", GitHubApp: "ci", MutableTTL: 3600}
		p := newTestProvider()
		store := newFakeStore()

		if err := p.scan(context.Background(), remote, store); err != nil {
			t.Fatalf("redirect=%v: scan: %v", redirect, err)
		}
		row, ok := store.rows[g.DownloadPath(privateApk)]
		if !ok || row.Name != "demo" || row.AssetID != g.AssetID(privateApk) {
			t.Fatalf("redirect=%v: row = %+v", redirect, row)
		}
		asset, presigned, browser := g.Hits()
		if asset == 0 || browser != 0 || (presigned > 0) != redirect {
			t.Errorf("redirect=%v: hits asset=%d presigned=%d browser=%d", redirect, asset, presigned, browser)
		}

		p.lastScan[remote.Name] = time.Now()
		const reqPath = "x86_64/demo-1.2.3-r0.apk"
		rec := httptest.NewRecorder()
		if p.ServeRemote(rec, httptest.NewRequest(http.MethodGet, "/x", nil), remote, reqPath, "https://x", store) {
			t.Fatalf("app remote .apk must fall through to the proxy, got %d", rec.Code)
		}
		up, ok, err := p.ResolveUpstream(context.Background(), remote, reqPath, "https://x", store)
		if err != nil || !ok || up.URL != provider.GitHubAssetAPIURL(remote, g.AssetID(privateApk)) || up.Accept != "application/octet-stream" {
			t.Fatalf("ResolveUpstream = %+v, %v, %v", up, ok, err)
		}
		legacy := store.rows[g.DownloadPath(privateApk)]
		legacy.AssetID = 0
		store.rows[legacy.FilePath] = legacy
		if up, ok, err := p.ResolveUpstream(context.Background(), remote, reqPath, "https://x", store); err != nil || !ok || up.Redirect != "https://x/api/v1/remote/github/"+legacy.FilePath {
			t.Errorf("no asset id: ResolveUpstream = %+v, %v, %v; want redirect", up, ok, err)
		}
		for _, missing := range []string{"x86_64/demo-9.9-r0.apk", "demo-1.2.3-r0.apk"} {
			if _, _, err := p.ResolveUpstream(context.Background(), remote, missing, "https://x", store); !errors.Is(err, provider.ErrUpstreamNotFound) {
				t.Errorf("%s: err = %v, want ErrUpstreamNotFound", missing, err)
			}
		}
	}
}

func TestGitHubPublicRemoteDoesNotResolve(t *testing.T) {
	fx := newGitHubFixture(t, true)
	p := newTestProvider()
	if _, ok, err := p.ResolveUpstream(context.Background(), fx.remote(), "x86_64/demo-1.2.3-r0.apk", "https://x", newFakeStore()); ok || err != nil {
		t.Fatalf("remote without github_app must not resolve: ok=%v err=%v", ok, err)
	}
}
