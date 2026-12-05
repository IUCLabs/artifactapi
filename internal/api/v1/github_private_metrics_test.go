package v1

import (
	"net/http"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/IUCLabs/artifactapi/internal/metrics"
	"github.com/IUCLabs/artifactapi/internal/testsupport"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

func cacheResult(repo string, pt models.PackageType, result string) float64 {
	return testutil.ToFloat64(metrics.CacheResults.WithLabelValues(repo, string(pt), "immutable", result))
}

func TestGitHubPrivateAssetMetrics(t *testing.T) {
	h, _ := npmTestServer(t)
	app := installTestApp(t, h)

	for _, c := range githubPrivateCases {
		g := testsupport.NewPrivateGitHub(t, "ghs_app", false, map[string][]byte{c.file: c.body})
		remote := githubRemote(t, h, c.pt, g.BaseURL(), app)
		primeIndex(t, h, remote, c.index)
		path := "/remote/" + remote + "/" + c.reqPath(g)
		size := float64(len(c.body))
		upSizes := sizeCount(t, c.pt, "immutable", metrics.SourceUpstream)
		cacheSizes := sizeCount(t, c.pt, "immutable", metrics.SourceCache)

		if w := proxyGet(h, path); w.Code != http.StatusOK || w.Header().Get("X-Artifact-Source") != "remote" {
			t.Fatalf("%s: uncached GET = %d %q", c.pt, w.Code, w.Header().Get("X-Artifact-Source"))
		}
		if got := cacheResult(remote, c.pt, "miss"); got != 1 {
			t.Errorf("%s: miss = %v, want 1", c.pt, got)
		}
		if got := servedBytes(remote, c.pt, "immutable", metrics.SourceUpstream); got != size {
			t.Errorf("%s: upstream served = %v, want %v", c.pt, got, size)
		}
		if got := sizeCount(t, c.pt, "immutable", metrics.SourceUpstream) - upSizes; got != 1 {
			t.Errorf("%s: upstream artifact sizes = %d, want 1", c.pt, got)
		}

		if w := proxyGet(h, path); w.Code != http.StatusOK || w.Header().Get("X-Artifact-Source") != "cache" {
			t.Fatalf("%s: cached GET = %d %q", c.pt, w.Code, w.Header().Get("X-Artifact-Source"))
		}
		if got := cacheResult(remote, c.pt, "hit"); got != 1 {
			t.Errorf("%s: hit = %v, want 1", c.pt, got)
		}
		if got := servedBytes(remote, c.pt, "immutable", metrics.SourceCache); got != size {
			t.Errorf("%s: cache served = %v, want %v", c.pt, got, size)
		}
		if got := sizeCount(t, c.pt, "immutable", metrics.SourceCache) - cacheSizes; got != 1 {
			t.Errorf("%s: cache artifact sizes = %d, want 1", c.pt, got)
		}

		if w := proxyDo(h, http.MethodHead, path); w.Code != http.StatusOK || w.Header().Get("X-Artifact-Source") != "cache" {
			t.Fatalf("%s: cached HEAD = %d %q", c.pt, w.Code, w.Header().Get("X-Artifact-Source"))
		}
		if got := cacheResult(remote, c.pt, "hit"); got != 2 {
			t.Errorf("%s: hit after HEAD = %v, want 2", c.pt, got)
		}
		if got := servedBytes(remote, c.pt, "immutable", metrics.SourceCache); got != size {
			t.Errorf("%s: cache served after HEAD = %v, want %v", c.pt, got, size)
		}

		missing := "/remote/" + remote + "/" + strings.Replace(c.reqPath(g), "demo", "missing", 1)
		if w := proxyGet(h, missing); w.Code != http.StatusNotFound {
			t.Fatalf("%s: unknown asset GET = %d, want 404", c.pt, w.Code)
		}
		if got := cacheResult(remote, c.pt, "notfound"); got != 1 {
			t.Errorf("%s: notfound = %v, want 1", c.pt, got)
		}
		immutable := 0.0
		for _, res := range cacheResultValues {
			immutable += cacheResult(remote, c.pt, res)
		}
		if immutable != 4 {
			t.Errorf("%s: immutable cache results = %v, want 4 (miss, hit, HEAD hit, notfound)", c.pt, immutable)
		}
	}
}
