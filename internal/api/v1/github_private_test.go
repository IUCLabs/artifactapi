package v1

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/IUCLabs/artifactapi/internal/githubauth/githubauthtest"
	_ "github.com/IUCLabs/artifactapi/internal/provider/alpine"
	_ "github.com/IUCLabs/artifactapi/internal/provider/deb"
	_ "github.com/IUCLabs/artifactapi/internal/provider/rpm"
	"github.com/IUCLabs/artifactapi/internal/testsupport"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

func githubRemote(t *testing.T, h *ProxyHandler, pt models.PackageType, baseURL, app string) string {
	t.Helper()
	name := fmt.Sprintf("%s-%d", pt, time.Now().UnixNano())
	r := &models.Remote{Name: name, PackageType: pt, RepoType: models.RepoTypeRemote, BaseURL: baseURL, ReleasesRemote: "github", GitHubApp: app, MutableTTL: 3600}
	if err := h.db.CreateRemote(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	return name
}

func proxyGet(h *ProxyHandler, path string) *httptest.ResponseRecorder {
	return proxyDo(h, http.MethodGet, path)
}

func proxyDo(h *ProxyHandler, method, path string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, nil)
	r.Host = "aa.example"
	r.Header.Set("X-Forwarded-Proto", "https")
	r.Header.Set("Accept", "*/*")
	w := httptest.NewRecorder()
	h.Routes().ServeHTTP(w, r)
	return w
}

func TestGitHubPrivateAssetDownloadProxiedPerRemote(t *testing.T) {
	h, _ := npmTestServer(t)
	app := installTestApp(t, h)

	for _, c := range githubPrivateCases {
		for _, redirect := range []bool{false, true} {
			g := testsupport.NewPrivateGitHub(t, "ghs_app", redirect, map[string][]byte{c.file: c.body})
			remote := githubRemote(t, h, c.pt, g.BaseURL(), app)
			primeIndex(t, h, remote, c.index)
			path := "/remote/" + remote + "/" + c.reqPath(g)

			for i, wantSource := range []string{"remote", "cache"} {
				w := proxyGet(h, path)
				if w.Code != http.StatusOK || w.Body.String() != string(c.body) {
					t.Fatalf("%s redirect=%v GET #%d = %d %s", c.pt, redirect, i, w.Code, w.Header().Get("Location"))
				}
				if got := w.Header().Get("X-Artifact-Source"); got != wantSource {
					t.Errorf("%s redirect=%v GET #%d source = %q, want %q", c.pt, redirect, i, got, wantSource)
				}
			}
			if _, presigned, browser := g.Hits(); browser != 0 || (presigned > 0) != redirect {
				t.Errorf("%s redirect=%v: presigned=%d browser=%d", c.pt, redirect, presigned, browser)
			}
			if _, err := h.db.Pool.Exec(context.Background(), `UPDATE `+c.table+` SET asset_id = 0 WHERE repo_name = $1`, remote); err != nil {
				t.Fatal(err)
			}
			if w := proxyGet(h, path); w.Code != http.StatusOK || w.Header().Get("X-Artifact-Source") != "cache" {
				t.Errorf("%s redirect=%v: cached download must not resolve, got %d %s", c.pt, redirect, w.Code, w.Header().Get("Location"))
			}
		}
	}
}

var githubPrivateCases = []struct {
	pt      models.PackageType
	table   string
	index   string
	file    string
	body    []byte
	reqPath func(g *testsupport.PrivateGitHub) string
}{
	{models.PackageGitHubRPM, "rpm_metadata", "repodata/repomd.xml", "demo-1.2-3.x86_64.rpm", testsupport.MinimalRPM("demo", "1.2", "3", "x86_64"),
		func(g *testsupport.PrivateGitHub) string { return g.DownloadPath("demo-1.2-3.x86_64.rpm") }},
	{models.PackageGitHubDeb, "deb_metadata", "Packages", "demo_1.2-3_amd64.deb", testsupport.MinimalDeb("demo", "1.2-3", "amd64"),
		func(g *testsupport.PrivateGitHub) string { return g.DownloadPath("demo_1.2-3_amd64.deb") }},
	{models.PackageGitHubAlpine, "alpine_metadata", "x86_64/APKINDEX.tar.gz", "demo-1.2.3-r0.apk", testsupport.MinimalApk("demo", "1.2.3-r0", "x86_64"),
		func(*testsupport.PrivateGitHub) string { return "x86_64/demo-1.2.3-r0.apk" }},
}

// primeIndex fetches a remote's index, which runs its first sync and records
// the repo visibility the next request loads with the remote.
func primeIndex(t *testing.T, h *ProxyHandler, remote, index string) {
	t.Helper()
	if w := proxyGet(h, "/remote/"+remote+"/"+index); w.Code != http.StatusOK {
		t.Fatalf("prime %s/%s = %d", remote, index, w.Code)
	}
}

func TestGitHubPrivateAssetHeadDoesNotDownload(t *testing.T) {
	h, _ := npmTestServer(t)
	app := installTestApp(t, h)
	for _, c := range githubPrivateCases {
		g := testsupport.NewPrivateGitHub(t, "ghs_app", false, map[string][]byte{c.file: c.body})
		remote := githubRemote(t, h, c.pt, g.BaseURL(), app)
		primeIndex(t, h, remote, c.index)
		syncHits, _, _ := g.Hits()
		path := "/remote/" + remote + "/" + c.reqPath(g)
		size := fmt.Sprint(len(c.body))

		w := proxyDo(h, http.MethodHead, path)
		if w.Code != http.StatusOK || w.Header().Get("Content-Length") != size || w.Header().Get("X-Artifact-Source") != "remote" {
			t.Fatalf("%s: uncached HEAD = %d length %q source %q", c.pt, w.Code, w.Header().Get("Content-Length"), w.Header().Get("X-Artifact-Source"))
		}
		if asset, _, _ := g.Hits(); asset != syncHits {
			t.Fatalf("%s: uncached HEAD downloaded the asset (%d -> %d hits)", c.pt, syncHits, asset)
		}

		if w := proxyGet(h, path); w.Code != http.StatusOK {
			t.Fatalf("%s: GET = %d", c.pt, w.Code)
		}
		fetched, _, _ := g.Hits()
		w = proxyDo(h, http.MethodHead, path)
		if w.Code != http.StatusOK || w.Header().Get("Content-Length") != size || w.Header().Get("X-Artifact-Source") != "cache" || w.Body.Len() != 0 {
			t.Fatalf("%s: cached HEAD = %d length %q source %q", c.pt, w.Code, w.Header().Get("Content-Length"), w.Header().Get("X-Artifact-Source"))
		}
		if asset, _, _ := g.Hits(); asset != fetched {
			t.Errorf("%s: cached HEAD hit the asset API", c.pt)
		}
	}
}

func installTestApp(t *testing.T, h *ProxyHandler) string {
	t.Helper()
	app := fmt.Sprintf("ci-%d", time.Now().UnixNano())
	if _, err := h.db.Pool.Exec(context.Background(),
		`INSERT INTO github_apps (name, app_id, installation_id, private_key, private_key_fingerprint) VALUES ($1, 1, 2, 'k', 'f')`, app); err != nil {
		t.Fatal(err)
	}
	githubauthtest.InstallApp(t, app, "ghs_app")
	return app
}

func TestGitHubPublicAppRemoteDownloadRedirects(t *testing.T) {
	h, _ := npmTestServer(t)
	app := installTestApp(t, h)
	for _, c := range githubPrivateCases {
		g := testsupport.NewPrivateGitHub(t, "ghs_app", false, map[string][]byte{c.file: c.body})
		g.SetPublic()
		remote := githubRemote(t, h, c.pt, g.BaseURL(), app)
		w := proxyGet(h, "/remote/"+remote+"/"+c.reqPath(g))
		if want := "https://aa.example/api/v1/remote/github/" + g.DownloadPath(c.file); w.Code != http.StatusFound || w.Header().Get("Location") != want {
			t.Errorf("%s: got %d Location %q, want 302 %q", c.pt, w.Code, w.Header().Get("Location"), want)
		}
		if asset, _, _ := g.Hits(); asset != 0 {
			t.Errorf("%s: public repo hit the asset API %d times", c.pt, asset)
		}
	}
}

func TestGitHubPublicAssetDownloadStillRedirects(t *testing.T) {
	h, _ := npmTestServer(t)
	g := testsupport.NewPrivateGitHub(t, "unused", false, nil)
	for pt, file := range map[models.PackageType]string{models.PackageGitHubRPM: "demo.rpm", models.PackageGitHubDeb: "demo.deb"} {
		remote := githubRemote(t, h, pt, g.BaseURL(), "")
		path := g.DownloadPath(file)
		w := proxyGet(h, "/remote/"+remote+"/"+path)
		if want := "https://aa.example/api/v1/remote/github/" + path; w.Code != http.StatusFound || w.Header().Get("Location") != want {
			t.Errorf("%s: got %d Location %q, want 302 %q", pt, w.Code, w.Header().Get("Location"), want)
		}
	}
}
