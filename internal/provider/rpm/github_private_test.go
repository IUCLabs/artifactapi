package rpm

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

const privateRPM = "demo-1.2-3.x86_64.rpm"

func privateFixture(t *testing.T, redirect bool) (*testsupport.PrivateGitHub, models.Remote, []byte) {
	t.Helper()
	githubauthtest.InstallApp(t, "ci", "ghs_app")
	body := testsupport.MinimalRPM("demo", "1.2", "3", "x86_64")
	g := testsupport.NewPrivateGitHub(t, "ghs_app", redirect, map[string][]byte{privateRPM: body})
	remote := models.Remote{
		Name:           "acme-rpm",
		PackageType:    models.PackageGitHubRPM,
		BaseURL:        g.BaseURL(),
		ReleasesRemote: "github",
		GitHubApp:      "ci",
		MutableTTL:     3600,
	}
	return g, remote, body
}

func TestGitHubPrivateAssetSync(t *testing.T) {
	for _, redirect := range []bool{false, true} {
		g, remote, body := privateFixture(t, redirect)
		p := newTestProvider()
		store := newFakeStore()

		if err := p.scan(context.Background(), remote, store); err != nil {
			t.Fatalf("redirect=%v: scan: %v", redirect, err)
		}
		row, ok := store.rows[g.DownloadPath(privateRPM)]
		if !ok || row.Name != "demo" || row.AssetID != g.AssetID(privateRPM) {
			t.Fatalf("redirect=%v: row = %+v, want demo with asset id %d", redirect, row, g.AssetID(privateRPM))
		}

		h, err := p.computeSHA256(context.Background(), remote, provider.GitHubAssetAPIURL(remote, row.AssetID))
		sum := sha256.Sum256(body)
		if err != nil || h != hex.EncodeToString(sum[:]) {
			t.Fatalf("redirect=%v: computeSHA256 = %q, %v", redirect, h, err)
		}

		asset, presigned, browser := g.Hits()
		if asset == 0 || browser != 0 {
			t.Errorf("redirect=%v: asset API hits %d, browser hits %d", redirect, asset, browser)
		}
		if (presigned > 0) != redirect {
			t.Errorf("redirect=%v: presigned hits %d", redirect, presigned)
		}
	}
}

func TestGitHubPrivateAssetDownloadResolvesAssetAPI(t *testing.T) {
	g, remote, _ := privateFixture(t, false)
	p := newTestProvider()
	store := newFakeStore()
	if err := p.scan(context.Background(), remote, store); err != nil {
		t.Fatalf("scan: %v", err)
	}
	p.lastScan[remote.Name] = time.Now()

	path := g.DownloadPath(privateRPM)
	rec := httptest.NewRecorder()
	if p.ServeRemote(rec, httptest.NewRequest(http.MethodGet, "/x", nil), remote, path, "https://x", store) {
		t.Fatalf("app remote .rpm must fall through to the proxy, got %d %s", rec.Code, rec.Header().Get("Location"))
	}

	up, ok, err := p.ResolveUpstream(context.Background(), remote, path, store)
	want := provider.Upstream{URL: provider.GitHubAssetAPIURL(remote, g.AssetID(privateRPM)), Accept: "application/octet-stream"}
	if err != nil || !ok || up != want {
		t.Fatalf("ResolveUpstream = %+v, %v, %v; want %+v", up, ok, err, want)
	}

	if _, _, err := p.ResolveUpstream(context.Background(), remote, "acme/tools/releases/download/v1/gone.rpm", store); !errors.Is(err, provider.ErrUpstreamNotFound) {
		t.Errorf("unsynced .rpm: err = %v, want ErrUpstreamNotFound", err)
	}
	if _, ok, err := p.ResolveUpstream(context.Background(), remote, "repodata/repomd.xml", store); ok || err != nil {
		t.Errorf("repodata must not resolve: ok=%v err=%v", ok, err)
	}
}

func TestGitHubPublicRemoteDownloadKeepsRedirect(t *testing.T) {
	fx := newGitHubFixture(t, true)
	p := newTestProvider()
	store := newFakeStore()
	remote := fx.remote()
	path := "acme/tools/releases/download/v1.2-3/demo-1.2-3.x86_64.rpm"

	if _, ok, err := p.ResolveUpstream(context.Background(), remote, path, store); ok || err != nil {
		t.Fatalf("remote without github_app must not resolve: ok=%v err=%v", ok, err)
	}
	rec := httptest.NewRecorder()
	if !p.ServeRemote(rec, httptest.NewRequest(http.MethodGet, "/x", nil), remote, path, "https://aa", store) {
		t.Fatal("ServeRemote did not handle .rpm")
	}
	if loc := rec.Header().Get("Location"); rec.Code != http.StatusFound || loc != "https://aa/api/v1/remote/github/"+path {
		t.Fatalf("got %d Location %q", rec.Code, loc)
	}
}

func TestGitHubAppRemoteRecordsMissingAssetID(t *testing.T) {
	g, remote, _ := privateFixture(t, false)
	p := newTestProvider()
	store := newFakeStore()
	if err := p.scan(context.Background(), remote, store); err != nil {
		t.Fatalf("scan: %v", err)
	}
	path := g.DownloadPath(privateRPM)
	legacy := store.rows[path]
	legacy.AssetID = 0
	store.rows[path] = legacy

	if err := p.scan(context.Background(), remote, store); err != nil {
		t.Fatalf("rescan: %v", err)
	}
	if got := store.rows[path].AssetID; got != g.AssetID(privateRPM) {
		t.Fatalf("AssetID after rescan = %d, want %d", got, g.AssetID(privateRPM))
	}
}
