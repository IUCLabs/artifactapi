package proxy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/IUCLabs/artifactapi/internal/metrics"
	"github.com/IUCLabs/artifactapi/internal/provider"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

func cacheCount(remote, result string) float64 {
	return testutil.ToFloat64(metrics.CacheResults.WithLabelValues(remote, string(models.PackageGeneric), "immutable", result))
}

func TestFetchCountsCacheMissThenHit(t *testing.T) {
	requireStack(t)
	ctx := context.Background()
	r := seed(t, genericRemote("met-cache"))
	p := prov(t, models.PackageGeneric)

	for range 2 {
		res, err := testEngine.Fetch(ctx, r, "blob.bin", p)
		if err != nil {
			t.Fatal(err)
		}
		readAll(t, res)
	}
	if got := cacheCount(r.Name, cacheMiss); got != 1 {
		t.Errorf("miss = %v, want 1", got)
	}
	if got := cacheCount(r.Name, cacheHit); got != 1 {
		t.Errorf("hit = %v, want 1", got)
	}
	if got := testutil.ToFloat64(metrics.UpstreamRequests.WithLabelValues(r.Name, "2xx")); got != 1 {
		t.Errorf("upstream 2xx = %v, want 1", got)
	}
}

func TestFetchCountsDeniedAndErrors(t *testing.T) {
	requireStack(t)
	ctx := context.Background()
	p := prov(t, models.PackageGeneric)

	denied := genericRemote("met-deny")
	denied.Blocklist = []string{`\.secret$`}
	_, _ = testEngine.Fetch(ctx, denied, "x.secret", p)
	if got := cacheCount(denied.Name, cacheDenied); got != 1 {
		t.Errorf("denied = %v, want 1", got)
	}

	r := seed(t, genericRemote("met-404"))
	if _, err := testEngine.Fetch(ctx, r, "missing", p); err == nil {
		t.Fatal("expected 404")
	}
	if got := cacheCount(r.Name, cacheNotFound); got != 1 {
		t.Errorf("notfound = %v, want 1", got)
	}
	if got := cacheCount(r.Name, cacheError); got != 0 {
		t.Errorf("error = %v, want 0 (an upstream 404 is notfound)", got)
	}
	if got := testutil.ToFloat64(metrics.UpstreamRequests.WithLabelValues(r.Name, "404")); got != 1 {
		t.Errorf("upstream 404 = %v, want 1", got)
	}
}

func TestFetchLabelsMutability(t *testing.T) {
	requireStack(t)
	ctx := context.Background()
	r := genericRemote("met-mutable")
	r.MutablePatterns = []string{`^blob\.bin$`}
	r = seed(t, r)
	res, err := testEngine.Fetch(ctx, r, "blob.bin", prov(t, models.PackageGeneric))
	if err != nil {
		t.Fatal(err)
	}
	readAll(t, res)
	if res.Mutability != "mutable" {
		t.Errorf("result mutability = %q, want mutable", res.Mutability)
	}
	if got := testutil.ToFloat64(metrics.CacheResults.WithLabelValues(r.Name, string(models.PackageGeneric), "mutable", cacheMiss)); got != 1 {
		t.Errorf("mutable miss = %v, want 1", got)
	}
	if got := cacheCount(r.Name, cacheMiss); got != 0 {
		t.Errorf("immutable miss = %v, want 0", got)
	}

	denied := genericRemote("met-deny-mut")
	denied.Blocklist = []string{`^pkg$`}
	_, _ = testEngine.Fetch(ctx, denied, "pkg", prov(t, models.PackageNPM))
	if got := testutil.ToFloat64(metrics.CacheResults.WithLabelValues(denied.Name, string(models.PackageGeneric), "mutable", cacheDenied)); got != 1 {
		t.Errorf("denied npm metadata = %v mutable, want 1", got)
	}
}

func TestFetchCountsCanceled(t *testing.T) {
	requireStack(t)
	r := seed(t, genericRemote("met-cancel"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := testEngine.Fetch(ctx, r, "blob.bin", prov(t, models.PackageGeneric)); err == nil {
		t.Fatal("expected canceled fetch to fail")
	}
	if got := cacheCount(r.Name, cacheCanceled); got != 1 {
		t.Errorf("canceled = %v, want 1", got)
	}
	if got := cacheCount(r.Name, cacheError); got != 0 {
		t.Errorf("error = %v, want 0", got)
	}
}

func TestPruneRemoteClients(t *testing.T) {
	a := clientForRemote(models.Remote{Name: "prune-a"})
	clientForRemote(models.Remote{Name: "prune-b"})
	PruneRemoteClients(map[string]bool{"prune-a": true})
	ForgetRemoteClients("prune-c")
	var names []string
	remoteClients.Range(func(k, _ any) bool {
		if n := k.(string); n == "prune-a" || n == "prune-b" {
			names = append(names, n)
		}
		return true
	})
	if len(names) != 1 || names[0] != "prune-a" {
		t.Errorf("clients left = %v, want [prune-a]", names)
	}
	if clientForRemote(models.Remote{Name: "prune-a"}) != a {
		t.Error("kept client was rebuilt")
	}
	ForgetRemoteClients("prune-a")
	if clientForRemote(models.Remote{Name: "prune-a"}) == a {
		t.Error("forgotten client was reused")
	}
}

func TestRemoteClientReplacedOnTimeoutChange(t *testing.T) {
	t.Cleanup(func() { ForgetRemoteClients("retimed") })
	a := clientForRemote(models.Remote{Name: "retimed"})
	if clientForRemote(models.Remote{Name: "retimed"}) != a {
		t.Fatal("unchanged remote got a new client")
	}
	b := clientForRemote(models.Remote{Name: "retimed", UpstreamResponseHeaderTimeout: 5})
	if b == a {
		t.Fatal("timeout change reused the old client")
	}
	n := 0
	remoteClients.Range(func(k, v any) bool {
		if k.(string) == "retimed" {
			n++
			if v.(*remoteClient).client != b {
				t.Error("cached client is not the current one")
			}
		}
		return true
	})
	if n != 1 {
		t.Errorf("cached clients for remote = %d, want 1", n)
	}
	if clientForRemote(models.Remote{Name: "retimed", UpstreamResponseHeaderTimeout: 5}) != b {
		t.Error("current client was rebuilt")
	}
}

func TestUpstreamConnectionErrorKind(t *testing.T) {
	requireStack(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	r := seed(t, models.Remote{Name: "met-refused", PackageType: models.PackageGeneric, RepoType: models.RepoTypeRemote, BaseURL: "http://" + addr})
	if _, err := testEngine.Fetch(context.Background(), r, "blob.bin", prov(t, models.PackageGeneric)); err == nil {
		t.Fatal("expected connection error")
	}
	if got := testutil.ToFloat64(metrics.UpstreamErrors.WithLabelValues(r.Name, "connection_refused")); got != 1 {
		t.Errorf("connection_refused = %v, want 1", got)
	}
}

func TestHeadCountsMissThenHit(t *testing.T) {
	requireStack(t)
	ctx := context.Background()
	r := seed(t, genericRemote("met-head"))
	p := prov(t, models.PackageGeneric)

	if _, err := testEngine.Head(ctx, r, "blob.bin", p); err != nil {
		t.Fatal(err)
	}
	res, err := testEngine.Fetch(ctx, r, "blob.bin", p)
	if err != nil {
		t.Fatal(err)
	}
	readAll(t, res)
	if _, err := testEngine.Head(ctx, r, "blob.bin", p); err != nil {
		t.Fatal(err)
	}
	if got := cacheCount(r.Name, cacheMiss); got != 2 {
		t.Errorf("miss = %v, want 2 (upstream HEAD and first GET)", got)
	}
	if got := cacheCount(r.Name, cacheHit); got != 1 {
		t.Errorf("hit = %v, want 1 (HEAD from stored metadata)", got)
	}

	denied := genericRemote("met-head-deny")
	denied.Blocklist = []string{`\.secret$`}
	_, _ = testEngine.Head(ctx, denied, "x.secret", p)
	if got := cacheCount(denied.Name, cacheDenied); got != 1 {
		t.Errorf("HEAD denied = %v, want 1", got)
	}
}

func TestWithoutCacheMetricsSkipsCounting(t *testing.T) {
	requireStack(t)
	ctx := WithoutCacheMetrics(context.Background())
	r := seed(t, genericRemote("met-uncounted"))
	p := prov(t, models.PackageGeneric)
	res, err := testEngine.Fetch(ctx, r, "blob.bin", p)
	if err != nil {
		t.Fatal(err)
	}
	readAll(t, res)
	if _, err := testEngine.Head(ctx, r, "blob.bin", p); err != nil {
		t.Fatal(err)
	}
	for _, result := range []string{cacheMiss, cacheHit} {
		if got := cacheCount(r.Name, result); got != 0 {
			t.Errorf("%s = %v, want 0", result, got)
		}
	}
}

func TestFailureOutcome(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	bg := context.Background()
	quarantined := &ProxyError{Status: http.StatusForbidden, Message: "quarantined", Published: time.Now(), Available: time.Now()}
	for _, tc := range []struct {
		name string
		ctx  context.Context
		err  error
		want string
	}{
		{"denied", bg, errDenied, cacheDenied},
		{"quarantined", bg, quarantined, cacheDenied},
		{"quarantine lookup down", bg, &ProxyError{Status: http.StatusServiceUnavailable, Message: "quarantine check unavailable"}, cacheError},
		{"circuit open", bg, errCircuitOpen, cacheCircuitOpen},
		{"upstream 404", bg, &ProxyError{Status: http.StatusNotFound}, cacheNotFound},
		{"upstream 410", bg, &ProxyError{Status: http.StatusGone}, cacheNotFound},
		{"wrapped 404", bg, fmt.Errorf("fetch: %w", &ProxyError{Status: http.StatusNotFound}), cacheNotFound},
		{"upstream 401", bg, &ProxyError{Status: http.StatusUnauthorized}, cacheClientError},
		{"upstream 429", bg, &ProxyError{Status: http.StatusTooManyRequests}, cacheClientError},
		{"upstream 502", bg, &ProxyError{Status: http.StatusBadGateway}, cacheError},
		{"transport", bg, &UpstreamError{Err: errors.New("connection refused")}, cacheError},
		{"pending", bg, fmt.Errorf("resolve: %w", provider.ErrUpstreamPending), cachePending},
		{"canceled err", bg, fmt.Errorf("get: %w", context.Canceled), cacheCanceled},
		{"canceled ctx", canceled, &ProxyError{Status: http.StatusNotFound}, cacheCanceled},
	} {
		if got := failureOutcome(tc.ctx, tc.err); got != tc.want {
			t.Errorf("%s: outcome = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestMutabilityOfDeniedPathKeepsProviderVerdict(t *testing.T) {
	if got := mutabilityOf(ClassDenied, prov(t, models.PackageNPM), "left-pad?write=true"); got != "mutable" {
		t.Errorf("denied npm packument = %q, want mutable", got)
	}
	if got := mutabilityOf(ClassDenied, prov(t, models.PackageNPM), "left-pad/-/left-pad-1.0.0.tgz"); got != "immutable" {
		t.Errorf("denied npm tarball = %q, want immutable", got)
	}
}

func TestCountFailureResolveErrors(t *testing.T) {
	r := genericRemote("met-resolve")
	p := prov(t, models.PackageGeneric)
	CountFailure(context.Background(), r, p, "blob.bin", fmt.Errorf("lookup: %w", provider.ErrUpstreamNotFound))
	CountFailure(context.Background(), r, p, "blob.bin", provider.ErrUpstreamPending)
	if got := cacheCount(r.Name, cacheNotFound); got != 1 {
		t.Errorf("notfound = %v, want 1", got)
	}
	if got := cacheCount(r.Name, cachePending); got != 1 {
		t.Errorf("pending = %v, want 1", got)
	}
	if got := cacheCount(r.Name, cacheError); got != 0 {
		t.Errorf("error = %v, want 0", got)
	}
	CountFailure(WithoutCacheMetrics(context.Background()), r, p, "blob.bin", provider.ErrUpstreamNotFound)
	if got := cacheCount(r.Name, cacheNotFound); got != 1 {
		t.Errorf("uncounted ctx notfound = %v, want 1", got)
	}
}
