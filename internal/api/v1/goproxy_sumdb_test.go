package v1

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/IUCLabs/artifactapi/internal/cache"
	"github.com/IUCLabs/artifactapi/internal/metrics"
	"github.com/IUCLabs/artifactapi/internal/provider/goproxy"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

var sumdbUpstreamStatus = map[string]int{
	"/lookup/example.com/broken@v1.0.0": http.StatusInternalServerError,
	"/lookup/example.com/gone@v1.0.0":   http.StatusGone,
	"/tile/8/0/x001/500":                http.StatusInternalServerError,
	"/tile/8/0/x001/410":                http.StatusGone,
	"/tile/8/0/x001/501.p/3":            http.StatusBadGateway,
}

type sumdbUpstream struct {
	mu    sync.Mutex
	hits  map[string]int
	auths []string
}

func (u *sumdbUpstream) count(path string) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.hits[path]
}

func sumdbTestServer(t *testing.T) (h *ProxyHandler, srvURL, remote string, up *sumdbUpstream) {
	t.Helper()
	h, srv := npmTestServer(t)
	up = &sumdbUpstream{hits: map[string]int{}}
	sumdb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up.mu.Lock()
		up.hits[r.URL.Path]++
		n := up.hits[r.URL.Path]
		up.auths = append(up.auths, r.Header.Get("Authorization"))
		up.mu.Unlock()
		if r.URL.Path == "/lookup/example.com/missing@v1.0.0" {
			http.Error(w, "not found: example.com/missing@v1.0.0", http.StatusNotFound)
			return
		}
		if status, ok := sumdbUpstreamStatus[r.URL.Path]; ok {
			http.Error(w, http.StatusText(status), status)
			return
		}
		_, _ = fmt.Fprintf(w, "%s#%d", r.URL.Path, n)
	}))
	t.Cleanup(sumdb.Close)
	prev := goproxy.SumDBUpstream
	goproxy.SumDBUpstream = sumdb.URL
	t.Cleanup(func() { goproxy.SumDBUpstream = prev })

	remote = fmt.Sprintf("go-sumdb-%d", time.Now().UnixNano())
	if err := h.db.CreateRemote(context.Background(), &models.Remote{
		Name: remote, PackageType: models.PackageGoProxy, RepoType: models.RepoTypeRemote,
		BaseURL: "http://127.0.0.1:1", Username: "user", Password: "secret", MutableTTL: 3600,
	}); err != nil {
		t.Fatal(err)
	}
	return h, srv.URL, remote, up
}

func sumdbRemoteBase(t *testing.T) (string, *sumdbUpstream) {
	t.Helper()
	_, srvURL, remote, up := sumdbTestServer(t)
	return srvURL + "/api/v1/remote/" + remote, up
}

func TestGoSumDBSupported(t *testing.T) {
	base, up := sumdbRemoteBase(t)
	if code, _ := npmDo(t, http.MethodGet, base+"/sumdb/sum.golang.org/supported", ""); code != http.StatusOK {
		t.Fatalf("supported = %d, want 200", code)
	}
	if up.count("/supported") != 0 {
		t.Error("supported should be answered locally")
	}
}

func TestGoSumDBRejectsOtherNames(t *testing.T) {
	base, up := sumdbRemoteBase(t)
	for _, p := range []string{
		"/sumdb/sum.golang.google.cn/supported",
		"/sumdb/evil.example.com/latest",
		"/sumdb/sum.golang.org/tile/8/0/12",
		"/sumdb/sum.golang.org/other",
	} {
		if code, _ := npmDo(t, http.MethodGet, base+p, ""); code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", p, code)
		}
	}
	if len(up.hits) != 0 {
		t.Errorf("rejected paths reached upstream: %v", up.hits)
	}
}

func TestGoSumDBCachesFullTiles(t *testing.T) {
	base, up := sumdbRemoteBase(t)
	for range 2 {
		code, body := npmDo(t, http.MethodGet, base+"/sumdb/sum.golang.org/tile/8/0/x001/234", "")
		if code != http.StatusOK || body != "/tile/8/0/x001/234#1" {
			t.Fatalf("tile = %d %q", code, body)
		}
	}
	if n := up.count("/tile/8/0/x001/234"); n != 1 {
		t.Errorf("full tile upstream hits = %d, want 1", n)
	}
	for _, a := range up.auths {
		if a != "" {
			t.Errorf("remote credentials sent to sumdb: %q", a)
		}
	}
}

func TestGoSumDBDoesNotCacheMutable(t *testing.T) {
	base, _ := sumdbRemoteBase(t)
	for _, p := range []string{"/latest", "/tile/8/0/x001/235.p/17"} {
		for i := 1; i <= 2; i++ {
			code, body := npmDo(t, http.MethodGet, base+"/sumdb/sum.golang.org"+p, "")
			if want := fmt.Sprintf("%s#%d", p, i); code != http.StatusOK || body != want {
				t.Fatalf("GET %s = %d %q, want %q", p, code, body, want)
			}
		}
	}
}

func TestGoSumDBLookupPassthrough(t *testing.T) {
	base, _ := sumdbRemoteBase(t)
	resp, err := http.Get(base + "/sumdb/sum.golang.org/lookup/github.com/google/uuid@v1.6.0")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(b) != "/lookup/github.com/google/uuid@v1.6.0#1" {
		t.Fatalf("lookup = %d %q", resp.StatusCode, b)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("lookup Cache-Control = %q, want no-store", cc)
	}
	code, body := npmDo(t, http.MethodGet, base+"/sumdb/sum.golang.org/lookup/example.com/missing@v1.0.0", "")
	if code != http.StatusNotFound || body != "not found: example.com/missing@v1.0.0\n" {
		t.Fatalf("missing lookup = %d %q, want upstream 404", code, body)
	}
}

func TestGoSumDBVirtual(t *testing.T) {
	h, srvURL, remote, up := sumdbTestServer(t)
	local := npmRepo(t, h, models.PackageGoProxy)
	name := fmt.Sprintf("go-virt-%d", time.Now().UnixNano())
	if err := h.db.CreateVirtual(context.Background(), &models.Virtual{
		Name: name, PackageType: models.PackageGoProxy, Members: []string{local, remote},
	}); err != nil {
		t.Fatal(err)
	}
	vbase := srvURL + "/api/v1/virtual/" + name
	if code, _ := npmDo(t, http.MethodGet, vbase+"/sumdb/sum.golang.org/supported", ""); code != http.StatusOK {
		t.Fatalf("virtual supported = %d", code)
	}
	if code, body := npmDo(t, http.MethodGet, vbase+"/sumdb/sum.golang.org/latest", ""); code != http.StatusOK || body != "/latest#1" {
		t.Fatalf("virtual latest = %d %q", code, body)
	}
	if code, _ := npmDo(t, http.MethodGet, vbase+"/sumdb/other.example.com/supported", ""); code != http.StatusNotFound {
		t.Fatalf("virtual other sumdb = %d, want 404", code)
	}
	if up.count("/latest") != 1 {
		t.Errorf("latest upstream hits = %d, want 1", up.count("/latest"))
	}
}

func TestGoSumDBVirtualMemberLookupError(t *testing.T) {
	h, _, remote, up := sumdbTestServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/sumdb/sum.golang.org/latest", nil)
	rec := httptest.NewRecorder()
	virt := models.Virtual{Name: "v", PackageType: models.PackageGoProxy, Members: []string{remote}}
	if !h.serveVirtualGoSumDB(rec, req, virt, "sumdb/sum.golang.org/latest") {
		t.Fatal("sumdb path not handled")
	}
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("member lookup error = %d, want 503", rec.Code)
	}
	if up.count("/latest") != 0 {
		t.Error("upstream reached despite member lookup error")
	}
}

func TestGoSumDBVirtualNoRemoteMember(t *testing.T) {
	h, srvURL, _, _ := sumdbTestServer(t)
	name := fmt.Sprintf("go-virt-nr-%d", time.Now().UnixNano())
	if err := h.db.CreateVirtual(context.Background(), &models.Virtual{
		Name: name, PackageType: models.PackageGoProxy, Members: []string{npmRepo(t, h, models.PackageGoProxy)},
	}); err != nil {
		t.Fatal(err)
	}
	if code, _ := npmDo(t, http.MethodGet, srvURL+"/api/v1/virtual/"+name+"/sumdb/sum.golang.org/latest", ""); code != http.StatusNotFound {
		t.Fatalf("virtual without remote member = %d, want 404", code)
	}
}

func TestGoSumDBUpstreamFailures(t *testing.T) {
	base, _ := sumdbRemoteBase(t)
	cases := []struct {
		name, path string
		want       int
	}{
		{"lookup 5xx", "/lookup/example.com/broken@v1.0.0", http.StatusInternalServerError},
		{"lookup 410", "/lookup/example.com/gone@v1.0.0", http.StatusGone},
		{"partial tile 5xx", "/tile/8/0/x001/501.p/3", http.StatusBadGateway},
		{"full tile 5xx", "/tile/8/0/x001/500", http.StatusInternalServerError},
		{"full tile 410", "/tile/8/0/x001/410", http.StatusGone},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if code, _ := npmDo(t, http.MethodGet, base+"/sumdb/sum.golang.org"+tc.path, ""); code != tc.want {
				t.Errorf("GET %s = %d, want %d", tc.path, code, tc.want)
			}
		})
	}
}

func TestGoSumDBUpstreamUnreachable(t *testing.T) {
	base, _ := sumdbRemoteBase(t)
	goproxy.SumDBUpstream = "http://127.0.0.1:1"
	for _, p := range []string{
		"/latest",
		"/lookup/github.com/google/uuid@v1.6.0",
		"/tile/8/0/x001/235.p/17",
		"/tile/8/0/x001/236",
	} {
		t.Run(p, func(t *testing.T) {
			if code, _ := npmDo(t, http.MethodGet, base+"/sumdb/sum.golang.org"+p, ""); code != http.StatusBadGateway {
				t.Errorf("GET %s = %d, want 502", p, code)
			}
		})
	}
}

func TestGoSumDBFailureKeepsModuleBreakerClosed(t *testing.T) {
	base, _ := sumdbRemoteBase(t)
	remote := base[strings.LastIndex(base, "/")+1:]
	goproxy.SumDBUpstream = "http://127.0.0.1:1"
	for i := range 6 {
		npmDo(t, http.MethodGet, fmt.Sprintf("%s/sumdb/sum.golang.org/tile/8/0/x002/%03d", base, i), "")
	}
	redis, err := cache.NewRedis(testRedis)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if n, _ := redis.GetCircuitFailures(ctx, goproxy.SumDBRemote(models.Remote{Name: remote}).BreakerName()); n == 0 {
		t.Fatal("sumdb failures not recorded on the sumdb breaker")
	}
	if n, _ := redis.GetCircuitFailures(ctx, remote); n != 0 {
		t.Errorf("module-download breaker failures = %d, want 0", n)
	}
}

func remoteRequest(ctx context.Context, method, remote, path string) *http.Request {
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("remoteName", remote)
	rctx.URLParams.Add("*", path)
	return httptest.NewRequestWithContext(context.WithValue(ctx, chi.RouteCtxKey, rctx), method, "/"+path, nil)
}

func TestGoSumDBRemoteLookupError(t *testing.T) {
	h, _, remote, up := sumdbTestServer(t)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	cases := []struct {
		name, remote, path string
		ctx                context.Context
		want               int
	}{
		{"sumdb db error", remote, "sumdb/sum.golang.org/latest", cancelled, http.StatusServiceUnavailable},
		{"module db error", remote, "github.com/google/uuid/@v/list", cancelled, http.StatusServiceUnavailable},
		{"sumdb unknown remote", "no-such-remote", "sumdb/sum.golang.org/latest", context.Background(), http.StatusNotFound},
	}
	for _, tc := range cases {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			t.Run(tc.name+" "+method, func(t *testing.T) {
				rec := httptest.NewRecorder()
				req := remoteRequest(tc.ctx, method, tc.remote, tc.path)
				if method == http.MethodHead {
					h.handleProxyHead(rec, req)
				} else {
					h.handleProxy(rec, req)
				}
				if rec.Code != tc.want {
					t.Errorf("%s %s = %d, want %d", method, tc.path, rec.Code, tc.want)
				}
			})
		}
	}
	if up.count("/latest") != 0 {
		t.Error("upstream reached despite remote lookup failure")
	}
}

func TestGoSumDBVirtualLookupError(t *testing.T) {
	h, _, _, _ := sumdbTestServer(t)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	cases := []struct {
		name, virtual, path string
		ctx                 context.Context
		want                int
	}{
		{"sumdb db error", "v", "sumdb/sum.golang.org/supported", cancelled, http.StatusServiceUnavailable},
		{"module db error", "v", "github.com/google/uuid/@v/list", cancelled, http.StatusServiceUnavailable},
		{"sumdb unknown virtual", "no-such-virtual", "sumdb/sum.golang.org/supported", context.Background(), http.StatusNotFound},
	}
	for _, tc := range cases {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			t.Run(tc.name+" "+method, func(t *testing.T) {
				rctx := chi.NewRouteContext()
				rctx.URLParams.Add("virtualName", tc.virtual)
				rctx.URLParams.Add("*", tc.path)
				req := httptest.NewRequestWithContext(context.WithValue(tc.ctx, chi.RouteCtxKey, rctx), method, "/"+tc.path, nil)
				rec := httptest.NewRecorder()
				h.handleVirtual(rec, req)
				if rec.Code != tc.want {
					t.Errorf("%s %s = %d, want %d", method, tc.path, rec.Code, tc.want)
				}
			})
		}
	}
}

func virtualRequest(method, virtual, path string) *http.Request {
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("virtualName", virtual)
	rctx.URLParams.Add("*", path)
	return httptest.NewRequestWithContext(context.WithValue(context.Background(), chi.RouteCtxKey, rctx), method, "/"+path, nil)
}

func sumdbVirtual(t *testing.T, h *ProxyHandler, remote string) string {
	t.Helper()
	name := fmt.Sprintf("go-virt-m-%d", time.Now().UnixNano())
	if err := h.db.CreateVirtual(context.Background(), &models.Virtual{
		Name: name, PackageType: models.PackageGoProxy, Members: []string{npmRepo(t, h, models.PackageGoProxy), remote},
	}); err != nil {
		t.Fatal(err)
	}
	return name
}

func servedAll(repo string) float64 {
	var n float64
	for _, m := range []string{"mutable", "immutable"} {
		for _, s := range []string{metrics.SourceCache, metrics.SourceUpstream, metrics.SourceLocal, metrics.SourceVirtual, metrics.SourceSynthesized} {
			n += servedBytes(repo, models.PackageGoProxy, m, s)
		}
	}
	return n
}

func sizeAll(t *testing.T) uint64 {
	t.Helper()
	var n uint64
	for _, m := range []string{"mutable", "immutable"} {
		for _, s := range []string{metrics.SourceCache, metrics.SourceUpstream, metrics.SourceLocal, metrics.SourceVirtual, metrics.SourceSynthesized} {
			n += sizeCount(t, models.PackageGoProxy, m, s)
		}
	}
	return n
}

func TestGoSumDBTileMetrics(t *testing.T) {
	h, _, remote, _ := sumdbTestServer(t)
	const path = "sumdb/sum.golang.org/tile/8/0/x003/001"
	sizes := sizeAll(t)

	rec := httptest.NewRecorder()
	h.handleProxy(rec, remoteRequest(context.Background(), http.MethodGet, remote, path))
	if rec.Code != http.StatusOK {
		t.Fatalf("tile = %d", rec.Code)
	}
	if got := servedBytes(remote, models.PackageGoProxy, "immutable", metrics.SourceUpstream); got != float64(rec.Body.Len()) {
		t.Errorf("tile served_bytes = %v, want %d", got, rec.Body.Len())
	}
	if got := sizeAll(t); got != sizes {
		t.Errorf("tile observed as artifact: artifact_size count %d -> %d", sizes, got)
	}
}

func TestGoSumDBVirtualTileCountedOnce(t *testing.T) {
	h, _, remote, _ := sumdbTestServer(t)
	virt := sumdbVirtual(t, h, remote)
	sizes := sizeAll(t)

	rec := httptest.NewRecorder()
	h.handleVirtual(rec, virtualRequest(http.MethodGet, virt, "sumdb/sum.golang.org/tile/8/0/x003/002"))
	if rec.Code != http.StatusOK {
		t.Fatalf("virtual tile = %d", rec.Code)
	}
	if got := servedAll(remote); got != float64(rec.Body.Len()) {
		t.Errorf("member served_bytes = %v, want %d", got, rec.Body.Len())
	}
	if got := servedAll(virt); got != 0 {
		t.Errorf("virtual served_bytes = %v, want 0 (counted under the member)", got)
	}
	if got := sizeAll(t); got != sizes {
		t.Errorf("virtual tile observed as artifact: artifact_size count %d -> %d", sizes, got)
	}
}

func TestGoSumDBPassthroughMetrics(t *testing.T) {
	h, _, remote, _ := sumdbTestServer(t)
	virt := sumdbVirtual(t, h, remote)
	sizes := sizeAll(t)
	served := func() float64 { return servedBytes(remote, models.PackageGoProxy, "mutable", metrics.SourceUpstream) }

	for _, p := range []string{"latest", "lookup/github.com/google/uuid@v1.6.0", "tile/8/0/x003/003.p/5", "supported"} {
		path := "sumdb/sum.golang.org/" + p
		for _, via := range []string{"remote", "virtual"} {
			t.Run(via+" "+p, func(t *testing.T) {
				before := served()
				get := httptest.NewRecorder()
				head := httptest.NewRecorder()
				if via == "remote" {
					h.handleProxy(get, remoteRequest(context.Background(), http.MethodGet, remote, path))
					h.handleProxyHead(head, remoteRequest(context.Background(), http.MethodHead, remote, path))
				} else {
					h.handleVirtual(get, virtualRequest(http.MethodGet, virt, path))
					h.handleVirtual(head, virtualRequest(http.MethodHead, virt, path))
				}
				if get.Code != http.StatusOK || head.Code != http.StatusOK {
					t.Fatalf("GET = %d, HEAD = %d", get.Code, head.Code)
				}
				if got := served() - before; got != float64(get.Body.Len()) {
					t.Errorf("served_bytes delta = %v, want %d", got, get.Body.Len())
				}
			})
		}
	}
	if got := servedAll(virt); got != 0 {
		t.Errorf("virtual served_bytes = %v, want 0", got)
	}
	if got := sizeAll(t); got != sizes {
		t.Errorf("passthrough observed as artifact: artifact_size count %d -> %d", sizes, got)
	}

	missing := httptest.NewRecorder()
	before := served()
	h.handleProxy(missing, remoteRequest(context.Background(), http.MethodGet, remote, "sumdb/sum.golang.org/lookup/example.com/missing@v1.0.0"))
	if missing.Code != http.StatusNotFound || served() != before {
		t.Errorf("upstream 404 = %d counted %v bytes", missing.Code, served()-before)
	}
}

func sumdbResult(remote, outcome string) float64 {
	return testutil.ToFloat64(metrics.CacheResults.WithLabelValues(remote, string(models.PackageGoProxy), "mutable", outcome))
}

func TestGoSumDBPassthroughCacheResults(t *testing.T) {
	h, _, remote, _ := sumdbTestServer(t)
	virt := sumdbVirtual(t, h, remote)
	cases := []struct{ path, want string }{
		{"supported", "miss"},
		{"latest", "miss"},
		{"lookup/github.com/google/uuid@v1.6.0", "miss"},
		{"tile/8/0/x003/004.p/5", "miss"},
		{"lookup/example.com/missing@v1.0.0", "notfound"},
		{"lookup/example.com/gone@v1.0.0", "notfound"},
		{"lookup/example.com/broken@v1.0.0", "error"},
		{"other", "notfound"},
	}
	for _, tc := range cases {
		path := "sumdb/sum.golang.org/" + tc.path
		for _, via := range []string{"remote", "virtual"} {
			t.Run(via+" "+tc.path, func(t *testing.T) {
				before, total := sumdbResult(remote, tc.want), cacheResults(remote, models.PackageGoProxy)
				if via == "remote" {
					h.handleProxy(httptest.NewRecorder(), remoteRequest(context.Background(), http.MethodGet, remote, path))
				} else {
					h.handleVirtual(httptest.NewRecorder(), virtualRequest(http.MethodGet, virt, path))
				}
				if got := sumdbResult(remote, tc.want) - before; got != 1 {
					t.Errorf("%s delta = %v, want 1", tc.want, got)
				}
				if got := cacheResults(remote, models.PackageGoProxy) - total; got != 1 {
					t.Errorf("cache_results delta = %v, want 1", got)
				}
			})
		}
	}
	if got := cacheResults(virt, models.PackageGoProxy); got != 0 {
		t.Errorf("virtual cache_results = %v, want 0 (counted under the member)", got)
	}
}

func TestGoSumDBPassthroughUnreachableCounted(t *testing.T) {
	h, _, remote, _ := sumdbTestServer(t)
	goproxy.SumDBUpstream = "http://127.0.0.1:1"
	before := sumdbResult(remote, "error")
	h.handleProxy(httptest.NewRecorder(), remoteRequest(context.Background(), http.MethodGet, remote, "sumdb/sum.golang.org/latest"))
	if got := sumdbResult(remote, "error") - before; got != 1 {
		t.Errorf("unreachable error delta = %v, want 1", got)
	}
}
