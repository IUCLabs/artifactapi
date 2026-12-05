package metrics

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
)

func TestMiddlewareLabelsByRoutePattern(t *testing.T) {
	r := chi.NewRouter()
	r.Use(Middleware)
	sub := chi.NewRouter()
	sub.Get("/remote/{remoteName}/*", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("hello"))
	})
	sub.Put("/remote/{remoteName}/*", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
	})
	r.Mount("/api/v1", sub)

	for _, p := range []string{"/api/v1/remote/one/a/b.rpm", "/api/v1/remote/two/c.rpm"} {
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, p, nil))
	}
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPut, "/api/v1/remote/one/x", nil))
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("PROPFIND", "/nope/secret-path", nil))

	const route = "/api/v1/remote/{remoteName}/*"
	if got := testutil.ToFloat64(HTTPRequests.WithLabelValues(route, "GET", "2xx")); got != 2 {
		t.Errorf("GET 2xx = %v, want 2", got)
	}
	if got := testutil.ToFloat64(HTTPRequests.WithLabelValues(route, "PUT", "4xx")); got != 1 {
		t.Errorf("PUT 4xx = %v, want 1", got)
	}
	if got := testutil.ToFloat64(HTTPRequests.WithLabelValues("unmatched", "other", "4xx")); got != 1 {
		t.Errorf("unmatched = %v, want 1", got)
	}
	if got := testutil.ToFloat64(HTTPResponseBytes.WithLabelValues(route)); got != 10 {
		t.Errorf("bytes = %v, want 10", got)
	}
	if got := testutil.ToFloat64(HTTPInFlight); got != 0 {
		t.Errorf("in flight = %v, want 0", got)
	}

	out, err := testutil.CollectAndFormat(HTTPRequests, expfmt.TypeTextPlain)
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"b.rpm", "one", "secret-path"} {
		if strings.Contains(string(out), leak) {
			t.Errorf("raw path fragment %q leaked into labels:\n%s", leak, out)
		}
	}
}

func TestServeExposesMetrics(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, ln) }()

	AuthAccepted.Inc()
	resp, err := http.Get("http://" + ln.Addr().String() + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	for _, want := range []string{"artifactapi_auth_tokens_accepted_total", "go_goroutines", "process_cpu_seconds_total"} {
		if !strings.Contains(string(body), want) {
			t.Errorf("missing %s", want)
		}
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("server did not shut down")
	}
}

func TestUpstreamCode(t *testing.T) {
	for code, want := range map[int]string{200: "2xx", 304: "3xx", 401: "401", 403: "403", 404: "404", 429: "429", 410: "4xx", 502: "5xx", 0: "unknown"} {
		if got := UpstreamCode(code); got != want {
			t.Errorf("UpstreamCode(%d) = %s, want %s", code, got, want)
		}
	}
}

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

func TestErrorKind(t *testing.T) {
	op := func(err error) error { return &net.OpError{Op: "dial", Net: "tcp", Err: err} }
	cases := map[string]error{
		"canceled":           fmt.Errorf("get: %w", context.Canceled),
		"timeout":            op(timeoutErr{}),
		"dns":                &net.DNSError{Err: "no such host", Name: "x"},
		"connection_refused": op(syscall.ECONNREFUSED),
		"connection_reset":   op(syscall.ECONNRESET),
		"tls":                errors.New("tls: handshake failure"),
		"connection":         op(errors.New("network unreachable")),
		"other":              errors.New("boom"),
	}
	for want, err := range cases {
		if got := ErrorKind(err); got != want {
			t.Errorf("ErrorKind(%v) = %s, want %s", err, got, want)
		}
	}
}

func TestTransportObservesUpstream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	c := &http.Client{Transport: &Transport{Base: http.DefaultTransport, Remote: "tr-remote"}}
	resp, err := c.Get(srv.URL + "/some/file")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if got := testutil.ToFloat64(UpstreamRequests.WithLabelValues("tr-remote", "429")); got != 1 {
		t.Errorf("429 = %v, want 1", got)
	}
	if got := testutil.CollectAndCount(UpstreamDuration, "artifactapi_upstream_request_duration_seconds"); got < 1 {
		t.Error("no duration observed")
	}
}

func TestObserveGitHubRateLimit(t *testing.T) {
	ObserveGitHubRateLimit("anonymous", http.Header{"X-Ratelimit-Remaining": {"42"}})
	ObserveGitHubRateLimit("anonymous", http.Header{})
	if got := testutil.ToFloat64(GitHubRateLimitRemaining.WithLabelValues("anonymous")); got != 42 {
		t.Errorf("remaining = %v, want 42", got)
	}
}

func TestObserveSync(t *testing.T) {
	ObserveSync("github_rpm", "sync-r", time.Now(), true, nil)
	ObserveSync("github_rpm", "sync-r", time.Now(), false, nil)
	ObserveSync("github_rpm", "sync-r", time.Now(), false, errors.New("x"))
	for result, want := range map[string]float64{"changed": 1, "unchanged": 1, "error": 1} {
		if got := testutil.ToFloat64(SyncScans.WithLabelValues("github_rpm", "sync-r", result)); got != want {
			t.Errorf("%s = %v, want %v", result, got, want)
		}
	}
	if got := testutil.ToFloat64(SyncLastSuccess.WithLabelValues("github_rpm", "sync-r")); got == 0 {
		t.Error("last success not set")
	}
}

func TestSetStorageDropsRemovedRemotes(t *testing.T) {
	SetStorage([]RemoteStorage{{Remote: "a", Objects: 3, Bytes: 30}, {Remote: "b", Objects: 1, Bytes: 10}})
	SetStorage([]RemoteStorage{{Remote: "a", Objects: 4, Bytes: 40}})
	if got := testutil.ToFloat64(StoredBytes.WithLabelValues("a")); got != 40 {
		t.Errorf("a bytes = %v, want 40", got)
	}
	if got := testutil.CollectAndCount(StoredObjects); got != 1 {
		t.Errorf("series = %d, want 1", got)
	}
}

func TestSetStorageKeepsLiveSeriesDuringUpdate(t *testing.T) {
	rows := []RemoteStorage{{Remote: "live", Objects: 1, Bytes: 1}}
	SetStorage(rows)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 200 {
			SetStorage(rows)
		}
	}()
	for {
		select {
		case <-done:
			return
		default:
		}
		if got := testutil.CollectAndCount(StoredObjects); got != 1 {
			t.Fatalf("series during update = %d, want 1", got)
		}
	}
}

func TestRunRefreshRunsImmediatelyWithoutJitter(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	ran := make(chan struct{}, 1)
	go RunRefresh(ctx, time.Hour, 0, func(context.Context) error {
		ran <- struct{}{}
		return errors.New("ignored")
	})
	select {
	case <-ran:
	case <-time.After(5 * time.Second):
		t.Fatal("refresh did not run")
	}
	cancel()
}

func TestRunRefreshTicksUntilCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	ran := make(chan struct{}, 8)
	done := make(chan struct{})
	go func() {
		RunRefresh(ctx, 10*time.Millisecond, 4*time.Millisecond, func(context.Context) error {
			ran <- struct{}{}
			return nil
		})
		close(done)
	}()
	for i := range 3 {
		select {
		case <-ran:
		case <-time.After(5 * time.Second):
			t.Fatalf("refresh %d did not run", i+1)
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("RunRefresh did not return after cancel")
	}
}

func TestRunRefreshBoundsEachRun(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	deadline := make(chan bool, 1)
	go RunRefresh(ctx, time.Hour, 0, func(rctx context.Context) error {
		_, ok := rctx.Deadline()
		deadline <- ok
		return nil
	})
	select {
	case ok := <-deadline:
		if !ok {
			t.Error("refresh context has no deadline")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("refresh did not run")
	}
}

func TestServeReturnsListenerError(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_ = ln.Close()
	done := make(chan error, 1)
	go func() { done <- Serve(context.Background(), ln) }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("Serve on a closed listener returned nil")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return")
	}
}

func TestObserveServedSkipsNonArtifactSize(t *testing.T) {
	m := &dto.Metric{}
	if err := ArtifactSize.WithLabelValues("npm", "mutable", "upstream").(prometheus.Metric).Write(m); err != nil {
		t.Fatal(err)
	}
	before := m.GetHistogram().GetSampleCount()
	ObserveServed("served-index", "npm", "mutable", "remote", false, 4096, nil)
	if got := testutil.ToFloat64(ServedBytes.WithLabelValues("served-index", "npm", "mutable", "upstream")); got != 4096 {
		t.Errorf("index served bytes = %v, want 4096", got)
	}
	if err := ArtifactSize.WithLabelValues("npm", "mutable", "upstream").(prometheus.Metric).Write(m); err != nil {
		t.Fatal(err)
	}
	if got := m.GetHistogram().GetSampleCount(); got != before {
		t.Errorf("index body observed as artifact size (%d -> %d)", before, got)
	}
}

func TestForgetRemoteDropsAllRemoteSeries(t *testing.T) {
	const gone, kept = "forget-gone", "forget-kept"
	for _, r := range []string{gone, kept} {
		CacheResults.WithLabelValues(r, "generic", "immutable", "hit").Inc()
		ObserveServed(r, "generic", "immutable", "cache", true, 5, nil)
		ObserveUpstream(r, time.Now(), &http.Response{StatusCode: 200}, nil)
		ObserveUpstream(r, time.Now(), nil, errors.New("boom"))
		ObserveSync("github_rpm", r, time.Now(), false, nil)
		DockerManifestPushes.WithLabelValues(r).Inc()
		DockerBlobUploads.WithLabelValues(r).Inc()
	}
	SetStorage([]RemoteStorage{{Remote: gone, Objects: 1}, {Remote: kept, Objects: 1}})

	ForgetRemote(gone)

	known := map[string]bool{}
	for _, r := range KnownRemotes() {
		known[r] = true
	}
	if known[gone] {
		t.Errorf("%s still exposed after ForgetRemote", gone)
	}
	if !known[kept] {
		t.Errorf("%s dropped by forgetting %s", kept, gone)
	}
	for _, v := range remoteVecs {
		if n := v.DeletePartialMatch(map[string]string{"remote": gone}); n != 0 {
			t.Errorf("%d series left for %s", n, gone)
		}
	}
	SetStorage([]RemoteStorage{{Remote: kept, Objects: 2}})
	if got := testutil.ToFloat64(StoredObjects.WithLabelValues(kept)); got != 2 {
		t.Errorf("kept objects = %v, want 2", got)
	}
}

func TestObserveServed(t *testing.T) {
	ObserveServed("served-src", "rpm", "immutable", "cache", true, 3, nil)
	ObserveServed("served-src", "rpm", "mutable", "remote", true, 2048, nil)
	ObserveServed("served-src", "rpm", "mutable", "remote", true, 7, errors.New("client went away"))
	if got := testutil.ToFloat64(ServedBytes.WithLabelValues("served-src", "rpm", "immutable", "cache")); got != 3 {
		t.Errorf("cache bytes = %v, want 3", got)
	}
	if got := testutil.ToFloat64(ServedBytes.WithLabelValues("served-src", "rpm", "mutable", "upstream")); got != 2055 {
		t.Errorf("upstream bytes = %v, want 2055", got)
	}
	m := &dto.Metric{}
	if err := ArtifactSize.WithLabelValues("rpm", "mutable", "upstream").(prometheus.Metric).Write(m); err != nil {
		t.Fatal(err)
	}
	h := m.GetHistogram()
	if h.GetSampleCount() != 1 || h.GetSampleSum() != 2048 {
		t.Errorf("size count/sum = %d/%v, want 1/2048 (incomplete responses are not observed)", h.GetSampleCount(), h.GetSampleSum())
	}
	for _, b := range h.GetBucket() {
		want := uint64(1)
		if b.GetUpperBound() < 2048 {
			want = 0
		}
		if b.GetCumulativeCount() != want {
			t.Errorf("bucket le=%v = %d, want %d", b.GetUpperBound(), b.GetCumulativeCount(), want)
		}
	}
	if n := len(h.GetBucket()); n != 11 {
		t.Errorf("buckets = %d, want 11", n)
	}
}

func TestObserveServedSources(t *testing.T) {
	for _, src := range []string{"cache", "local", "virtual", "synthesized", "remote", "bogus"} {
		ObserveServed("served-sources", "generic", "immutable", src, true, 1, nil)
	}
	for src, want := range map[string]float64{"cache": 1, "local": 1, "virtual": 1, "synthesized": 1, "upstream": 2} {
		if got := testutil.ToFloat64(ServedBytes.WithLabelValues("served-sources", "generic", "immutable", src)); got != want {
			t.Errorf("source %s = %v, want %v", src, got, want)
		}
	}
	if got := testutil.ToFloat64(ServedBytes.WithLabelValues("served-sources", "generic", "immutable", "bogus")); got != 0 {
		t.Errorf("unknown source kept as its own series: %v", got)
	}
}

func TestObserveUpstreamSkipsCanceled(t *testing.T) {
	ObserveUpstream("up-cancel", time.Now(), nil, fmt.Errorf("get: %w", context.Canceled))
	for _, r := range KnownRemotes() {
		if r == "up-cancel" {
			t.Error("canceled round trip created a series")
		}
	}
	ObserveUpstream("up-cancel", time.Now(), nil, fmt.Errorf("get: %w", context.DeadlineExceeded))
	if got := testutil.ToFloat64(UpstreamErrors.WithLabelValues("up-cancel", "timeout")); got != 1 {
		t.Errorf("timeout errors = %v, want 1", got)
	}
}

func TestMutability(t *testing.T) {
	if Mutability(true) != "mutable" || Mutability(false) != "immutable" {
		t.Error("unexpected mutability labels")
	}
}

func TestRegisterPoolReplacesEarlierPool(t *testing.T) {
	for _, n := range []string{"2", "6"} {
		pool, err := pgxpool.New(context.Background(), "postgres://u@127.0.0.1:1/db?pool_max_conns="+n)
		if err != nil {
			t.Fatal(err)
		}
		defer pool.Close()
		if err := RegisterPool(pool.Stat); err != nil {
			t.Fatal(err)
		}
	}
	want := "# HELP artifactapi_db_pool_max_connections Maximum pool size.\n# TYPE artifactapi_db_pool_max_connections gauge\nartifactapi_db_pool_max_connections 6\n"
	if err := testutil.GatherAndCompare(Registry, strings.NewReader(want), "artifactapi_db_pool_max_connections"); err != nil {
		t.Error(err)
	}
}

func TestServeWaitsForShutdown(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, ln) }()
	resp, err := http.Get("http://" + ln.Addr().String() + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if c, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second); err == nil {
		_ = c.Close()
		t.Error("listener still accepting after Serve returned")
	}
}

func TestPoolCollector(t *testing.T) {
	pool, err := pgxpool.New(context.Background(), "postgres://u@127.0.0.1:1/db?pool_max_conns=4")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	c := NewPoolCollector(pool.Stat)
	if got := testutil.CollectAndCount(c); got != 9 {
		t.Errorf("collected %d metrics, want 9", got)
	}
	want := "# HELP artifactapi_db_pool_max_connections Maximum pool size.\n# TYPE artifactapi_db_pool_max_connections gauge\nartifactapi_db_pool_max_connections 4\n"
	if err := testutil.CollectAndCompare(c, strings.NewReader(want), "artifactapi_db_pool_max_connections"); err != nil {
		t.Error(err)
	}
}

func TestJitterDelayBounds(t *testing.T) {
	lowest := func(int64) int64 { return 0 }
	highest := func(n int64) int64 { return n - 1 }
	cases := []struct {
		name         string
		base, jitter time.Duration
		int64n       func(int64) int64
		want         time.Duration
	}{
		{"no jitter", time.Minute, 0, highest, time.Minute},
		{"lowest draw", time.Minute, time.Second, lowest, time.Minute},
		{"highest draw", time.Minute, time.Second, highest, time.Minute + time.Second - 1},
		{"negative base clamps", -time.Second, 0, lowest, 0},
	}
	for _, c := range cases {
		if got := jitterDelay(c.base, c.jitter, c.int64n); got != c.want {
			t.Errorf("%s: jitterDelay = %v, want %v", c.name, got, c.want)
		}
	}
	interval, jitter := 15*time.Minute, 90*time.Second
	for range 1000 {
		d := jitterDelay(interval-jitter/2, jitter, rand.Int64N)
		if d < interval-jitter/2 || d >= interval+jitter/2 {
			t.Fatalf("tick delay %v outside [%v, %v)", d, interval-jitter/2, interval+jitter/2)
		}
		if f := jitterDelay(0, jitter, rand.Int64N); f < 0 || f >= jitter {
			t.Fatalf("first delay %v outside [0, %v)", f, jitter)
		}
	}
}
