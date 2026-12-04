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

		remote.GitHubPrivate = true
		p.lastScan[remote.Name] = time.Now()
		const reqPath = "x86_64/demo-1.2.3-r0.apk"
		rec := httptest.NewRecorder()
		if p.ServeRemote(rec, httptest.NewRequest(http.MethodGet, "/x", nil), remote, reqPath, "https://x", store) {
			t.Fatalf("app remote .apk must fall through to the proxy, got %d", rec.Code)
		}
		if cachePath, owned := p.UpstreamPath(remote, "./"+reqPath); !owned || cachePath != reqPath {
			t.Fatalf("UpstreamPath = %q, %v", cachePath, owned)
		}
		up, err := p.ResolveUpstream(context.Background(), remote, reqPath, "https://x", store)
		if err != nil || up.URL != provider.GitHubAssetAPIURL(remote, g.AssetID(privateApk)) || up.Accept != "application/octet-stream" {
			t.Fatalf("ResolveUpstream = %+v, %v", up, err)
		}
		legacy := store.rows[g.DownloadPath(privateApk)]
		legacy.AssetID = 0
		store.rows[legacy.FilePath] = legacy
		if _, err := p.ResolveUpstream(context.Background(), remote, reqPath, "https://x", store); !errors.Is(err, provider.ErrUpstreamPending) {
			t.Errorf("private, no asset id: err = %v, want ErrUpstreamPending", err)
		}
		public := remote
		public.GitHubPrivate = false
		if up, err := p.ResolveUpstream(context.Background(), public, reqPath, "https://x", store); err != nil || up.Redirect != "https://x/api/v1/remote/github/"+legacy.FilePath {
			t.Errorf("public, no asset id: ResolveUpstream = %+v, %v; want redirect", up, err)
		}
		for _, missing := range []string{"x86_64/demo-9.9-r0.apk", "demo-1.2.3-r0.apk"} {
			if _, err := p.ResolveUpstream(context.Background(), remote, missing, "https://x", store); !errors.Is(err, provider.ErrUpstreamNotFound) {
				t.Errorf("%s: err = %v, want ErrUpstreamNotFound", missing, err)
			}
		}
	}
}

func TestGitHubPublicRemoteDoesNotResolve(t *testing.T) {
	fx := newGitHubFixture(t, true)
	p := newTestProvider()
	remote := fx.remote()
	remote.GitHubPrivate = true
	if _, owned := p.UpstreamPath(remote, "x86_64/demo-1.2.3-r0.apk"); owned {
		t.Fatal("remote without github_app must not own downloads")
	}
}

func TestGitHubPrivateRederiveEvictsCachedDownload(t *testing.T) {
	githubauthtest.InstallApp(t, "ci", "ghs_app")
	g := testsupport.NewPrivateGitHub(t, "ghs_app", false, map[string][]byte{privateApk: testsupport.MinimalApk("demo", "1.2.3-r0", "x86_64")})
	remote := models.Remote{Name: "acme-apk", PackageType: models.PackageGitHubAlpine, BaseURL: g.BaseURL(), ReleasesRemote: "github", GitHubApp: "ci", MutableTTL: 3600}
	p := newTestProvider()
	ev := &testsupport.EvictRecorder{}
	p.evictor = ev
	store := newFakeStore()
	if err := p.scan(context.Background(), remote, store); err != nil {
		t.Fatalf("scan: %v", err)
	}
	g.Replace(privateApk, testsupport.MinimalApk("demo", "1.2.4-r0", "x86_64"))
	if err := p.scan(context.Background(), remote, store); err != nil {
		t.Fatalf("rescan: %v", err)
	}
	if row := store.rows[g.DownloadPath(privateApk)]; row.Version != "1.2.4-r0" {
		t.Fatalf("row not re-derived: %+v", row)
	}
	if got := ev.Paths(); len(got) != 2 || got[1] != remote.Name+"/x86_64/demo-1.2.3-r0.apk" {
		t.Fatalf("evicted %v, want the old row's per-arch download path", got)
	}
}
