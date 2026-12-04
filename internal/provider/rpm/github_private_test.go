package rpm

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

func serveRPM(p *GitHubProvider, remote models.Remote, path string, store *fakeStore) (*httptest.ResponseRecorder, bool) {
	p.lastScan[remote.Name] = time.Now()
	rec := httptest.NewRecorder()
	return rec, p.ServeRemote(rec, httptest.NewRequest(http.MethodGet, "/x", nil), remote, path, "https://aa", store)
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
		if private, _ := store.GitHubRepoPrivate(context.Background(), remote.PackageType, remote.Name); !private {
			t.Errorf("redirect=%v: sync did not record the repo as private", redirect)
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

func TestGitHubPrivateAppRemoteDownloadUsesAssetAPI(t *testing.T) {
	g, remote, _ := privateFixture(t, false)
	p := newTestProvider()
	store := newFakeStore()
	if err := p.scan(context.Background(), remote, store); err != nil {
		t.Fatalf("scan: %v", err)
	}

	path := g.DownloadPath(privateRPM)
	if rec, handled := serveRPM(p, remote, path, store); handled {
		t.Fatalf("private .rpm must fall through to the proxy, got %d %s", rec.Code, rec.Header().Get("Location"))
	}
	up, ok, err := p.ResolveUpstream(context.Background(), remote, path, "https://aa", store)
	want := provider.Upstream{URL: provider.GitHubAssetAPIURL(remote, g.AssetID(privateRPM)), Accept: "application/octet-stream"}
	if err != nil || !ok || up != want {
		t.Fatalf("ResolveUpstream = %+v, %v, %v; want %+v", up, ok, err, want)
	}
	if _, ok, err := p.ResolveUpstream(context.Background(), remote, "repodata/repomd.xml", "https://aa", store); ok || err != nil {
		t.Errorf("repodata must not resolve: ok=%v err=%v", ok, err)
	}
}

func TestGitHubPublicAppRemoteKeepsRedirect(t *testing.T) {
	g, remote, _ := privateFixture(t, false)
	g.SetPublic()
	p := newTestProvider()
	store := newFakeStore()
	if err := p.scan(context.Background(), remote, store); err != nil {
		t.Fatalf("scan: %v", err)
	}
	path := g.DownloadPath(privateRPM)
	if _, ok := store.rows[path]; !ok {
		t.Fatalf("public repo row missing: %+v", store.rows)
	}
	if asset, _, browser := g.Hits(); asset != 0 || browser == 0 {
		t.Errorf("public sync must read browser_download_url: asset=%d browser=%d", asset, browser)
	}

	rec, handled := serveRPM(p, remote, path, store)
	if !handled || rec.Code != http.StatusFound || rec.Header().Get("Location") != "https://aa/api/v1/remote/github/"+path {
		t.Fatalf("got handled=%v %d Location %q", handled, rec.Code, rec.Header().Get("Location"))
	}
}

func TestGitHubStaleAssetIDUpdatedInPlace(t *testing.T) {
	g, remote, _ := privateFixture(t, false)
	p := newTestProvider()
	store := newFakeStore()
	if err := p.scan(context.Background(), remote, store); err != nil {
		t.Fatalf("scan: %v", err)
	}
	path := g.DownloadPath(privateRPM)
	stale := store.rows[path]
	stale.AssetID = 1
	store.rows[path] = stale
	before, _, _ := g.Hits()

	if err := p.scan(context.Background(), remote, store); err != nil {
		t.Fatalf("rescan: %v", err)
	}
	if got := store.rows[path].AssetID; got != g.AssetID(privateRPM) {
		t.Fatalf("AssetID after rescan = %d, want %d", got, g.AssetID(privateRPM))
	}
	if after, _, _ := g.Hits(); store.deletes != 0 || after != before {
		t.Errorf("stale id must not delete or re-derive: deletes=%d asset hits %d -> %d", store.deletes, before, after)
	}
}

func TestGitHubZeroAssetIDFallsBackToRedirect(t *testing.T) {
	_, remote, _ := privateFixture(t, false)
	p := newTestProvider()
	path := "acme/tools/releases/download/v1/legacy.rpm"
	up, ok, err := p.ResolveUpstream(context.Background(), remote, path, "https://aa", newFakeStore())
	if err != nil || !ok || up != (provider.Upstream{Redirect: "https://aa/api/v1/remote/github/" + path}) {
		t.Fatalf("ResolveUpstream = %+v, %v, %v; want redirect", up, ok, err)
	}
}

func TestGitHubMissingAssetIDsSkipETag(t *testing.T) {
	g, remote, _ := privateFixture(t, false)
	p := newTestProvider()
	store := newFakeStore()
	etag, _, err := p.scanWithState(context.Background(), remote, store, "")
	if err != nil || etag != testsupport.ReleasesETag {
		t.Fatalf("scan: etag %q, %v", etag, err)
	}
	if _, changed, err := p.scanWithState(context.Background(), remote, store, etag); err != nil || changed {
		t.Fatalf("complete ids must keep the 304: changed=%v err=%v", changed, err)
	}

	path := g.DownloadPath(privateRPM)
	legacy := store.rows[path]
	legacy.AssetID = 0
	store.rows[path] = legacy
	if _, changed, err := p.scanWithState(context.Background(), remote, store, etag); err != nil || !changed {
		t.Fatalf("missing ids must bypass the ETag: changed=%v err=%v", changed, err)
	}
	if got := store.rows[path].AssetID; got != g.AssetID(privateRPM) {
		t.Fatalf("AssetID = %d, want %d", got, g.AssetID(privateRPM))
	}
}
