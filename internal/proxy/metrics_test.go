package proxy

import (
	"context"
	"net"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/IUCLabs/artifactapi/internal/metrics"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

func cacheCount(remote, result string) float64 {
	return testutil.ToFloat64(metrics.CacheResults.WithLabelValues(remote, string(models.PackageGeneric), result))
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
	size := float64(len("immutable blob"))
	if got := testutil.ToFloat64(metrics.ServedBytes.WithLabelValues(r.Name, "upstream")); got != size {
		t.Errorf("upstream bytes = %v, want %v", got, size)
	}
	if got := testutil.ToFloat64(metrics.ServedBytes.WithLabelValues(r.Name, "cache")); got != size {
		t.Errorf("cache bytes = %v, want %v", got, size)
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
	if got := cacheCount(r.Name, cacheError); got != 1 {
		t.Errorf("error = %v, want 1", got)
	}
	if got := testutil.ToFloat64(metrics.UpstreamRequests.WithLabelValues(r.Name, "404")); got != 1 {
		t.Errorf("upstream 404 = %v, want 1", got)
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
