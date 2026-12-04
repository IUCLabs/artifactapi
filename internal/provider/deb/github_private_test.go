package deb

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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

		remote.GitHubPrivate = true
		p.lastScan[remote.Name] = time.Now()
		rec := httptest.NewRecorder()
		if p.ServeRemote(rec, httptest.NewRequest(http.MethodGet, "/x", nil), remote, path, "https://x", store) {
			t.Fatalf("app remote .deb must fall through to the proxy, got %d", rec.Code)
		}
		cachePath, owned := p.UpstreamPath(remote, "./"+path)
		if !owned || cachePath != path {
			t.Fatalf("UpstreamPath = %q, %v", cachePath, owned)
		}
		up, err := p.ResolveUpstream(context.Background(), remote, cachePath, "https://x", store)
		if err != nil || up.URL != provider.GitHubAssetAPIURL(remote, g.AssetID(privateDeb)) || up.Accept != "application/octet-stream" || up.Size != int64(len(body)) {
			t.Fatalf("ResolveUpstream = %+v, %v", up, err)
		}
		if _, err := p.ResolveUpstream(context.Background(), remote, "acme/tools/releases/download/v1/unknown.deb", "https://x", store); !errors.Is(err, provider.ErrUpstreamNotFound) {
			t.Errorf("no row: err = %v, want ErrUpstreamNotFound", err)
		}
		legacy := store.rows[path]
		legacy.AssetID = 0
		store.rows[path] = legacy
		if _, err := p.ResolveUpstream(context.Background(), remote, path, "https://x", store); !errors.Is(err, provider.ErrUpstreamPending) {
			t.Errorf("private, no asset id: err = %v, want ErrUpstreamPending", err)
		}
		remote.GitHubPrivate = false
		if up, err := p.ResolveUpstream(context.Background(), remote, path, "https://x", store); err != nil || up.Redirect != "https://x/api/v1/remote/github/"+path {
			t.Errorf("public, no asset id: ResolveUpstream = %+v, %v; want redirect", up, err)
		}
	}
}

func TestGitHubPublicRemoteDoesNotResolve(t *testing.T) {
	fx := newGitHubFixture(t, true)
	p := newTestProvider()
	remote := fx.remote()
	remote.GitHubPrivate = true
	if _, owned := p.UpstreamPath(remote, demoPath); owned {
		t.Fatal("remote without github_app must not own downloads")
	}
	remote.GitHubApp, remote.GitHubPrivate = "ci", false
	if _, owned := p.UpstreamPath(remote, demoPath); owned {
		t.Fatal("public app remote must not own downloads")
	}
}

func TestGitHubPrivateRederiveEvictsCachedDownload(t *testing.T) {
	githubauthtest.InstallApp(t, "ci", "ghs_app")
	g := testsupport.NewPrivateGitHub(t, "ghs_app", false, map[string][]byte{privateDeb: testsupport.MinimalDeb("demo", "1.2-3", "amd64")})
	remote := models.Remote{Name: "acme-deb", PackageType: models.PackageGitHubDeb, BaseURL: g.BaseURL(), ReleasesRemote: "github", GitHubApp: "ci", MutableTTL: 3600}
	p := newTestProvider()
	ev := &testsupport.EvictRecorder{}
	p.evictor = ev
	store := newFakeStore()
	if err := p.scan(context.Background(), remote, store); err != nil {
		t.Fatalf("scan: %v", err)
	}
	g.Replace(privateDeb, testsupport.MinimalDeb("demo", "1.2-4", "amd64"))
	if err := p.scan(context.Background(), remote, store); err != nil {
		t.Fatalf("rescan: %v", err)
	}
	path := g.DownloadPath(privateDeb)
	if row := store.rows[path]; row.Version != "1.2-4" || row.AssetID != g.AssetID(privateDeb) {
		t.Fatalf("row not re-derived: %+v", row)
	}
	if got := ev.Paths(); len(got) != 2 || got[1] != remote.Name+"/"+path {
		t.Fatalf("evicted %v, want [%s/* %s/%s]", got, remote.Name, remote.Name, path)
	}
}
