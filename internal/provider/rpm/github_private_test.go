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
		if private, _, _ := store.GitHubRepoState(context.Background(), remote.PackageType, remote.Name); !private {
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
	g, remote, body := privateFixture(t, false)
	p := newTestProvider()
	store := newFakeStore()
	if err := p.scan(context.Background(), remote, store); err != nil {
		t.Fatalf("scan: %v", err)
	}
	remote.GitHubPrivate = true

	path := g.DownloadPath(privateRPM)
	if rec, handled := serveRPM(p, remote, path, store); handled {
		t.Fatalf("private .rpm must fall through to the proxy, got %d %s", rec.Code, rec.Header().Get("Location"))
	}
	cachePath, owned := p.UpstreamPath(remote, "./"+path)
	if !owned || cachePath != path {
		t.Fatalf("UpstreamPath = %q, %v; want %q, true", cachePath, owned, path)
	}
	up, err := p.ResolveUpstream(context.Background(), remote, cachePath, "https://aa", store)
	want := provider.Upstream{URL: provider.GitHubAssetAPIURL(remote, g.AssetID(privateRPM)), Accept: "application/octet-stream", Size: int64(len(body))}
	if err != nil || up != want {
		t.Fatalf("ResolveUpstream = %+v, %v; want %+v", up, err, want)
	}
}

func TestGitHubUpstreamPathOwnership(t *testing.T) {
	p := newTestProvider()
	private := models.Remote{PackageType: models.PackageGitHubRPM, GitHubApp: "ci", GitHubPrivate: true}
	public := private
	public.GitHubPrivate = false
	noApp := private
	noApp.GitHubApp = ""
	for _, c := range []struct {
		remote models.Remote
		path   string
		want   bool
	}{
		{private, "a/x.rpm", true},
		{private, "repodata/repomd.xml", false},
		{private, "a/x.txt", false},
		{public, "a/x.rpm", false},
		{noApp, "a/x.rpm", false},
	} {
		if _, got := p.UpstreamPath(c.remote, c.path); got != c.want {
			t.Errorf("UpstreamPath(app=%q private=%v, %q) = %v, want %v", c.remote.GitHubApp, c.remote.GitHubPrivate, c.path, got, c.want)
		}
	}
}

// visibilityFailStore fails every repo state read, so a download that consults
// it rather than the loaded remote would surface an error.
type visibilityFailStore struct {
	*fakeStore
	reads int
}

func (s *visibilityFailStore) GitHubRepoState(context.Context, models.PackageType, string) (bool, string, error) {
	s.reads++
	return false, "", errors.New("db down")
}

func TestGitHubDownloadVisibilityComesFromRemote(t *testing.T) {
	_, remote, _ := privateFixture(t, false)
	p := newTestProvider()
	store := &visibilityFailStore{fakeStore: newFakeStore()}
	const path = "acme/tools/releases/download/v1/x.rpm"

	p.lastScan[remote.Name] = time.Now()
	rec := httptest.NewRecorder()
	if !p.ServeRemote(rec, httptest.NewRequest(http.MethodGet, "/x", nil), remote, path, "https://aa", store) ||
		rec.Code != http.StatusFound || rec.Header().Get("Location") != "https://aa/api/v1/remote/github/"+path {
		t.Fatalf("unknown visibility must fail open to the 302, got %d %q", rec.Code, rec.Header().Get("Location"))
	}

	remote.GitHubPrivate = true
	rec = httptest.NewRecorder()
	if p.ServeRemote(rec, httptest.NewRequest(http.MethodGet, "/x", nil), remote, path, "https://aa", store) {
		t.Fatalf("private remote .rpm must fall through, got %d", rec.Code)
	}
	if store.reads != 0 {
		t.Errorf("downloads read repo state %d times, want 0", store.reads)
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

	up, err := p.ResolveUpstream(context.Background(), remote, path, "https://aa", store)
	if err != nil || up != (provider.Upstream{Redirect: "https://aa/api/v1/remote/github/" + path}) {
		t.Fatalf("public: ResolveUpstream = %+v, %v; want redirect", up, err)
	}
	remote.GitHubPrivate = true
	if up, err := p.ResolveUpstream(context.Background(), remote, path, "https://aa", store); !errors.Is(err, provider.ErrUpstreamPending) {
		t.Fatalf("private: ResolveUpstream = %+v, %v; want ErrUpstreamPending", up, err)
	}
}

func TestGitHubUnknownPathNotFound(t *testing.T) {
	_, remote, _ := privateFixture(t, false)
	remote.GitHubPrivate = true
	p := newTestProvider()
	up, err := p.ResolveUpstream(context.Background(), remote, "acme/tools/releases/download/v1/unknown.rpm", "https://aa", newFakeStore())
	if !errors.Is(err, provider.ErrUpstreamNotFound) {
		t.Fatalf("ResolveUpstream = %+v, %v; want ErrUpstreamNotFound", up, err)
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

func TestGitHubPrivateRederiveEvictsCachedDownload(t *testing.T) {
	g, remote, _ := privateFixture(t, false)
	p := newTestProvider()
	ev := &testsupport.EvictRecorder{}
	p.evictor = ev
	store := newFakeStore()
	if err := p.scan(context.Background(), remote, store); err != nil {
		t.Fatalf("scan: %v", err)
	}
	path := g.DownloadPath(privateRPM)
	if got := ev.Paths(); len(got) != 0 {
		t.Fatalf("first sync evicted %v", got)
	}

	g.Replace(privateRPM, testsupport.MinimalRPM("demo", "1.2", "4", "x86_64"))
	ev.Err = errors.New("redis down")
	if err := p.scan(context.Background(), remote, store); err == nil {
		t.Fatal("failed eviction must fail the scan")
	}
	if row := store.rows[path]; row.Release != "3" {
		t.Fatalf("failed eviction must keep the old row for a retry, got release %q", row.Release)
	}

	ev.Err = nil
	if err := p.scan(context.Background(), remote, store); err != nil {
		t.Fatalf("rescan: %v", err)
	}
	if row := store.rows[path]; row.Release != "4" || row.AssetID != g.AssetID(privateRPM) {
		t.Fatalf("row not re-derived: %+v", row)
	}
	if got := ev.Paths(); len(got) != 1 || got[0] != remote.Name+"/"+path {
		t.Fatalf("evicted %v, want [%s/%s]", got, remote.Name, path)
	}

	g.Remove(privateRPM)
	if err := p.scan(context.Background(), remote, store); err != nil {
		t.Fatalf("prune scan: %v", err)
	}
	if _, ok := store.rows[path]; ok {
		t.Fatal("removed asset row not pruned")
	}
	if got := ev.Paths(); len(got) != 2 || got[1] != remote.Name+"/"+path {
		t.Fatalf("prune evicted %v", got)
	}
}

func TestGitHubPublicAppRederiveEvicts(t *testing.T) {
	g, remote, _ := privateFixture(t, false)
	g.SetPublic()
	p := newTestProvider()
	ev := &testsupport.EvictRecorder{}
	p.evictor = ev
	store := newFakeStore()
	if err := p.scan(context.Background(), remote, store); err != nil {
		t.Fatalf("scan: %v", err)
	}
	g.Replace(privateRPM, testsupport.MinimalRPM("demo", "1.2", "4", "x86_64"))
	if err := p.scan(context.Background(), remote, store); err != nil {
		t.Fatalf("rescan: %v", err)
	}
	g.Remove(privateRPM)
	if err := p.scan(context.Background(), remote, store); err != nil {
		t.Fatalf("prune scan: %v", err)
	}
	want := remote.Name + "/" + g.DownloadPath(privateRPM)
	if got := ev.Paths(); len(got) != 2 || got[0] != want || got[1] != want {
		t.Fatalf("public app remote evicted %v; bytes cached while private must go", got)
	}
}

func TestGitHubNoAppRemoteDoesNotEvict(t *testing.T) {
	ev := &testsupport.EvictRecorder{}
	if err := provider.EvictGitHubDownload(context.Background(), ev, models.Remote{Name: "r", GitHubPrivate: true}, "a/x.rpm"); err != nil {
		t.Fatal(err)
	}
	if got := ev.Paths(); len(got) != 0 {
		t.Fatalf("remote without github_app evicted %v", got)
	}
}

func TestGitHubVisibilityCheckedOnlyOnChangedListing(t *testing.T) {
	g, remote, _ := privateFixture(t, false)
	p := newTestProvider()
	store := newFakeStore()
	etag, _, err := p.scanWithState(context.Background(), remote, store, "")
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if _, repoETag, _ := store.GitHubRepoState(context.Background(), remote.PackageType, remote.Name); repoETag == "" {
		t.Fatal("first sync did not record the repo ETag")
	}
	if total, _ := g.RepoHits(); total != 1 {
		t.Fatalf("first sync repo API hits %d, want 1", total)
	}

	if _, changed, err := p.scanWithState(context.Background(), remote, store, etag); err != nil || changed {
		t.Fatalf("rescan: changed=%v err=%v", changed, err)
	}
	if total, _ := g.RepoHits(); total != 1 {
		t.Fatalf("an unchanged listing must not check visibility: repo API hits %d", total)
	}

	g.Replace(privateRPM, testsupport.MinimalRPM("demo", "1.2", "4", "x86_64"))
	if _, changed, err := p.scanWithState(context.Background(), remote, store, etag); err != nil || !changed {
		t.Fatalf("changed rescan: changed=%v err=%v", changed, err)
	}
	if total, notModified := g.RepoHits(); total != 2 || notModified != 1 {
		t.Fatalf("repo API hits %d, 304s %d; want 2, 1", total, notModified)
	}
	if private, _, _ := store.GitHubRepoState(context.Background(), remote.PackageType, remote.Name); !private {
		t.Fatal("a 304 must keep the stored private flag")
	}
}

func TestGitHubVisibilityCheckedWhenNeverRecorded(t *testing.T) {
	g, remote, _ := privateFixture(t, false)
	p := newTestProvider()
	store := newFakeStore()
	etag, _, err := p.scanWithState(context.Background(), remote, store, "")
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if err := store.SetGitHubRepoState(context.Background(), remote.PackageType, remote.Name, false, ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.scanWithState(context.Background(), remote, store, etag); err != nil {
		t.Fatalf("rescan: %v", err)
	}
	if total, _ := g.RepoHits(); total != 2 {
		t.Fatalf("unrecorded visibility must be checked before a 304: repo API hits %d, want 2", total)
	}
	if private, _, _ := store.GitHubRepoState(context.Background(), remote.PackageType, remote.Name); !private {
		t.Fatal("visibility not re-recorded")
	}
}
