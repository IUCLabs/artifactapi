package proxy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/IUCLabs/artifactapi/internal/provider/goproxy"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

func sumdbTestRemote(t *testing.T, status *atomic.Int32) (models.Remote, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(int(status.Load()))
	}))
	t.Cleanup(srv.Close)
	r := goproxy.SumDBRemote(models.Remote{Name: fmt.Sprintf("sumdb-pt-%d", time.Now().UnixNano()), PackageType: models.PackageGoProxy, RepoType: models.RepoTypeRemote})
	r.BaseURL = srv.URL
	return r, &hits
}

func passthrough(r models.Remote) error {
	res, err := testEngine.Passthrough(context.Background(), r, "sumdb/sum.golang.org/latest", goproxy.SumDBProvider{})
	if err == nil {
		_ = res.Body.Close()
	}
	return err
}

func TestPassthroughDoesNotOpenBreakerOn5xx(t *testing.T) {
	requireStack(t)
	var status atomic.Int32
	status.Store(http.StatusInternalServerError)
	r, hits := sumdbTestRemote(t, &status)
	for range defaultCircuitThreshold + 1 {
		res, err := testEngine.Passthrough(context.Background(), r, "sumdb/sum.golang.org/latest", goproxy.SumDBProvider{})
		if err != nil {
			t.Fatalf("passthrough on upstream 5xx: %v", err)
		}
		_ = res.Body.Close()
		if res.Status != http.StatusInternalServerError {
			t.Errorf("passthrough status = %d, want 500", res.Status)
		}
	}
	if n := hits.Load(); n != defaultCircuitThreshold+1 {
		t.Errorf("upstream hits = %d, want %d", n, defaultCircuitThreshold+1)
	}
	if n, _ := testCache.GetCircuitFailures(context.Background(), r.BreakerName()); n != 0 {
		t.Errorf("sumdb breaker failures after 5xx = %d, want 0", n)
	}
}

func TestPassthroughOpensBreakerOnNetworkErrors(t *testing.T) {
	requireStack(t)
	r := goproxy.SumDBRemote(models.Remote{Name: fmt.Sprintf("sumdb-pt-open-%d", time.Now().UnixNano())})
	r.BaseURL = "http://127.0.0.1:1"
	for range defaultCircuitThreshold {
		if err := passthrough(r); !isNetworkError(err) {
			t.Fatalf("passthrough to dead upstream = %v, want network error", err)
		}
	}
	var pe *ProxyError
	err := passthrough(r)
	if !errors.As(err, &pe) || pe.Status != http.StatusBadGateway {
		t.Fatalf("passthrough with open breaker = %v, want 502", err)
	}
	if got := failureOutcome(context.Background(), err); got != cacheCircuitOpen {
		t.Errorf("open breaker outcome = %q, want %q", got, cacheCircuitOpen)
	}
	if n, _ := testCache.GetCircuitFailures(context.Background(), r.Name); n != 0 {
		t.Errorf("module breaker failures = %d, want 0", n)
	}
}

func TestPassthroughRecordsNetworkFailure(t *testing.T) {
	requireStack(t)
	r := goproxy.SumDBRemote(models.Remote{Name: fmt.Sprintf("sumdb-pt-net-%d", time.Now().UnixNano())})
	r.BaseURL = "http://127.0.0.1:1"
	if err := passthrough(r); !isNetworkError(err) {
		t.Fatalf("passthrough to dead upstream = %v, want network error", err)
	}
	if n, _ := testCache.GetCircuitFailures(context.Background(), r.BreakerName()); n != 1 {
		t.Errorf("sumdb breaker failures = %d, want 1", n)
	}
}

func TestPassthroughSuccessResetsBreaker(t *testing.T) {
	requireStack(t)
	var status atomic.Int32
	status.Store(http.StatusOK)
	r, _ := sumdbTestRemote(t, &status)
	testEngine.circuit.RecordFailure(context.Background(), r.BreakerName())
	status.Store(http.StatusNotFound)
	if err := passthrough(r); err != nil {
		t.Fatalf("passthrough: %v", err)
	}
	if n, _ := testCache.GetCircuitFailures(context.Background(), r.BreakerName()); n != 1 {
		t.Errorf("sumdb breaker failures after 404 = %d, want 1 (untouched)", n)
	}
	status.Store(http.StatusOK)
	if err := passthrough(r); err != nil {
		t.Fatalf("passthrough: %v", err)
	}
	if n, _ := testCache.GetCircuitFailures(context.Background(), r.BreakerName()); n != 0 {
		t.Errorf("sumdb breaker failures after 200 = %d, want 0", n)
	}
}

func TestEvictSumDBTileWaitsForSumDBFetchLock(t *testing.T) {
	requireStack(t)
	r := seed(t, models.Remote{Name: fmt.Sprintf("evict-sumdb-%d", time.Now().UnixNano()), PackageType: models.PackageGoProxy, RepoType: models.RepoTypeRemote, BaseURL: "http://127.0.0.1:1"})
	const path = "sumdb/sum.golang.org/tile/8/0/x001/236"
	holdLock(t, goproxy.SumDBRemote(r).BreakerName(), path)
	prev := testEngine.evictLockWait
	testEngine.evictLockWait = 100 * time.Millisecond
	t.Cleanup(func() { testEngine.evictLockWait = prev })

	var pe *ProxyError
	if err := testEngine.Evict(context.Background(), r.Name, path); !errors.As(err, &pe) || pe.Status != http.StatusServiceUnavailable {
		t.Fatalf("evict under sumdb fetch lock = %v, want 503", err)
	}
}
