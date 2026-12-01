package proxy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	_ "github.com/IUCLabs/artifactapi/internal/provider/docker"
	"github.com/IUCLabs/artifactapi/pkg/models"
	goredis "github.com/redis/go-redis/v9"
)

// registry mimics Docker Hub: manifests need a bearer token from /token, and
// either side can be switched to fail with a given status. With requireAuth,
// only the token issued for bot/pat basic credentials is accepted.
type registry struct {
	*httptest.Server
	manifestStatus atomic.Int32
	tokenStatus    atomic.Int32
	manifestGET    atomic.Int64
	requireAuth    atomic.Bool
	tokenAuths     atomic.Int64
	manifestHits   atomic.Int64
	tokenRealm     atomic.Pointer[string]
}

func newRegistry(t *testing.T) *registry {
	reg := &registry{}
	reg.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			if s := reg.tokenStatus.Load(); s != 0 {
				w.WriteHeader(int(s))
				return
			}
			tok := "anonymous"
			if u, p, ok := r.BasicAuth(); ok && u == "bot" && p == "pat" {
				reg.tokenAuths.Add(1)
				tok = "authed"
			}
			_, _ = w.Write([]byte(`{"token":"` + tok + `","expires_in":300}`))
		case "/v2/library/alpine/manifests/latest":
			reg.manifestHits.Add(1)
			if s := reg.manifestStatus.Load(); s != 0 {
				w.WriteHeader(int(s))
				return
			}
			if auth := r.Header.Get("Authorization"); auth == "" || (reg.requireAuth.Load() && auth != "Bearer authed") {
				realm := reg.URL + "/token"
				if p := reg.tokenRealm.Load(); p != nil {
					realm = *p
				}
				w.Header().Set("Www-Authenticate", `Bearer realm="`+realm+`",service="registry.docker.io",scope="repository:library/alpine:pull"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			reg.manifestGET.Add(1)
			w.Header().Set("Content-Type", "application/vnd.oci.image.index.v1+json")
			_, _ = w.Write([]byte(`{"schemaVersion":2}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(reg.Close)
	return reg
}

func dropTokens(t *testing.T, remote string) {
	t.Helper()
	opts, err := goredis.ParseURL(testRedis)
	if err != nil {
		t.Fatal(err)
	}
	c := goredis.NewClient(opts)
	defer func() { _ = c.Close() }()
	keys, err := c.Keys(context.Background(), "token:"+remote+":*").Result()
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) > 0 {
		_ = c.Del(context.Background(), keys...).Err()
	}
}

const alpineLatest = "library/alpine/manifests/latest"

func dockerRemote(name, baseURL string, staleOnError bool) models.Remote {
	return models.Remote{
		Name: name, PackageType: models.PackageDocker, RepoType: models.RepoTypeRemote,
		BaseURL: baseURL, MutableTTL: 60, StaleOnError: staleOnError,
	}
}

// warmManifest caches the manifest, then expires it so the next fetch goes upstream.
func warmManifest(t *testing.T, e *Engine, r models.Remote) {
	t.Helper()
	res, err := e.Fetch(context.Background(), r, alpineLatest, prov(t, models.PackageDocker))
	if err != nil {
		t.Fatalf("warm fetch: %v", err)
	}
	_ = readAll(t, res)
	_ = testCache.ForgetPath(context.Background(), r.Name, alpineLatest)
	dropTokens(t, r.Name)
}

func TestDocker429ServesCachedCopy(t *testing.T) {
	requireStack(t)
	reg := newRegistry(t)
	e := NewEngine(testDB, testCache, testEngine.store)
	r := seed(t, dockerRemote("eng-docker-429", reg.URL, false))
	warmManifest(t, e, r)

	for name, status := range map[string]*atomic.Int32{"manifest": &reg.manifestStatus, "token": &reg.tokenStatus} {
		status.Store(http.StatusTooManyRequests)
		res, err := e.Fetch(context.Background(), r, alpineLatest, prov(t, models.PackageDocker))
		if err != nil {
			t.Fatalf("%s 429 with a cached manifest: %v", name, err)
		}
		if body := readAll(t, res); body != `{"schemaVersion":2}` || res.Source != "cache" {
			t.Errorf("%s 429: got %q from %s, want the cached manifest", name, body, res.Source)
		}
		hits := reg.manifestHits.Load()
		res, err = e.Fetch(context.Background(), r, alpineLatest, prov(t, models.PackageDocker))
		if err != nil {
			t.Fatalf("%s refetch after serving stale: %v", name, err)
		}
		_ = readAll(t, res)
		if n := reg.manifestHits.Load(); n != hits || res.Source != "cache" {
			t.Errorf("%s refetch within mutable_ttl went upstream (%d manifest hits, source %s), want the re-armed TTL to serve the cache", name, n-hits, res.Source)
		}
		status.Store(0)
		_ = testCache.ForgetPath(context.Background(), r.Name, alpineLatest)
		dropTokens(t, r.Name)
	}
	if n := reg.manifestGET.Load(); n != 1 {
		t.Errorf("upstream manifest GETs = %d, want only the initial fetch", n)
	}
}

func TestDocker429WithoutCacheFails(t *testing.T) {
	requireStack(t)
	reg := newRegistry(t)
	reg.manifestStatus.Store(http.StatusTooManyRequests)
	r := seed(t, dockerRemote("eng-docker-429-cold", reg.URL, true))

	_, err := testEngine.Fetch(context.Background(), r, alpineLatest, prov(t, models.PackageDocker))
	var pe *ProxyError
	if !errors.As(err, &pe) || pe.Status != http.StatusTooManyRequests {
		t.Errorf("cold 429 = %v, want a 429 ProxyError", err)
	}
}

func TestDocker5xxServesStaleOnlyWithStaleOnError(t *testing.T) {
	requireStack(t)
	for _, side := range []string{"manifest", "token"} {
		for _, staleOnError := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/stale_on_error=%v", side, staleOnError), func(t *testing.T) {
				reg := newRegistry(t)
				e := NewEngine(testDB, testCache, testEngine.store)
				r := seed(t, dockerRemote(fmt.Sprintf("eng-docker-5xx-%s-%v", side, staleOnError), reg.URL, staleOnError))
				warmManifest(t, e, r)
				if side == "manifest" {
					reg.manifestStatus.Store(http.StatusServiceUnavailable)
				} else {
					reg.tokenStatus.Store(http.StatusServiceUnavailable)
				}

				res, err := e.Fetch(context.Background(), r, alpineLatest, prov(t, models.PackageDocker))
				if staleOnError {
					if err != nil {
						t.Fatalf("5xx with stale_on_error: %v", err)
					}
					if body := readAll(t, res); body != `{"schemaVersion":2}` || res.Source != "cache" {
						t.Errorf("got %q from %s, want the cached manifest", body, res.Source)
					}
					return
				}
				var pe *ProxyError
				if !errors.As(err, &pe) || pe.Status != http.StatusServiceUnavailable {
					t.Errorf("5xx without stale_on_error = %v, want a 503 ProxyError", err)
				}
			})
		}
	}
}

func TestDockerTokenEndpoint5xxIsProxyError(t *testing.T) {
	requireStack(t)
	reg := newRegistry(t)
	reg.tokenStatus.Store(http.StatusBadGateway)
	r := seed(t, dockerRemote("eng-docker-token-5xx", reg.URL, true))
	p := prov(t, models.PackageDocker)
	var pe *ProxyError

	if _, err := testEngine.Fetch(context.Background(), r, alpineLatest, p); !errors.As(err, &pe) || pe.Status != http.StatusBadGateway {
		t.Errorf("fetch with token endpoint 502 = %v, want a 502 ProxyError, not 401", err)
	}
	if _, err := testEngine.Head(context.Background(), r, alpineLatest, p); !errors.As(err, &pe) || pe.Status != http.StatusBadGateway {
		t.Errorf("head with token endpoint 502 = %v, want a 502 ProxyError, not 401", err)
	}
}

func TestDockerTokenEndpointUnreachableServesStale(t *testing.T) {
	requireStack(t)
	dead := httptest.NewServer(http.NotFoundHandler())
	realm := dead.URL + "/token"
	dead.Close()
	reg := newRegistry(t)
	e := NewEngine(testDB, testCache, testEngine.store)
	r := seed(t, dockerRemote("eng-docker-token-down", reg.URL, true))
	warmManifest(t, e, r)
	reg.tokenRealm.Store(&realm)

	res, err := e.Fetch(context.Background(), r, alpineLatest, prov(t, models.PackageDocker))
	if err != nil {
		t.Fatalf("unreachable token endpoint with stale_on_error: %v", err)
	}
	if body := readAll(t, res); body != `{"schemaVersion":2}` || res.Source != "cache" {
		t.Errorf("got %q from %s, want the cached manifest", body, res.Source)
	}
}

func TestDockerClientErrorsNeverServeStale(t *testing.T) {
	requireStack(t)
	for _, status := range []int{http.StatusNotFound, http.StatusForbidden} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			reg := newRegistry(t)
			e := NewEngine(testDB, testCache, testEngine.store)
			r := seed(t, dockerRemote(fmt.Sprintf("eng-docker-%d", status), reg.URL, true))
			warmManifest(t, e, r)
			reg.manifestStatus.Store(int32(status))

			_, err := e.Fetch(context.Background(), r, alpineLatest, prov(t, models.PackageDocker))
			var pe *ProxyError
			if !errors.As(err, &pe) || pe.Status != status {
				t.Errorf("upstream %d on a cached path = %v, want the %d, not the cached copy", status, err, status)
			}
		})
	}
}

func TestUpstreamStatusIgnoresLocalErrors(t *testing.T) {
	local := []error{
		&ProxyError{Status: http.StatusServiceUnavailable, Message: "quarantine check unavailable"},
		&ProxyError{Status: http.StatusBadGateway, Message: "no upstream base_url configured"},
		errors.New("plain"),
	}
	for _, err := range local {
		if s := upstreamStatus(err); s != 0 {
			t.Errorf("upstreamStatus(%v) = %d, want 0 for a local error", err, s)
		}
	}
	wrapped := fmt.Errorf("fetch: %w", &ProxyError{Status: http.StatusTooManyRequests, Upstream: true})
	if s := upstreamStatus(wrapped); s != http.StatusTooManyRequests {
		t.Errorf("upstreamStatus(upstream 429) = %d, want 429", s)
	}
}
