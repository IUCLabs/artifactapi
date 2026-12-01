package proxy

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/IUCLabs/artifactapi/internal/provider/docker"
	"github.com/IUCLabs/artifactapi/pkg/models"
	goredis "github.com/redis/go-redis/v9"
)

type fakeSecrets struct {
	mu     sync.Mutex
	fields map[string]string
	err    error
	reads  int
}

func (f *fakeSecrets) Read(_ context.Context, path string) (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	if f.err != nil {
		return nil, f.err
	}
	if path != "kv/data/dockerhub" {
		return nil, errors.New("not found")
	}
	return f.fields, nil
}

func (f *fakeSecrets) set(fields map[string]string, err error) {
	f.mu.Lock()
	f.fields, f.err = fields, err
	f.mu.Unlock()
}

func credRemote() models.Remote {
	return models.Remote{Name: "creds", RepoType: models.RepoTypeRemote, VaultCredentialsPath: "kv/data/dockerhub"}
}

func TestWithCredentialsCachesAndRefreshes(t *testing.T) {
	secrets := &fakeSecrets{fields: map[string]string{"username": "bot", "password": "pat1"}}
	e := &Engine{}
	e.SetSecretReader(secrets)
	now := time.Unix(1_700_000_000, 0)
	e.creds.now = func() time.Time { return now }

	r, err := e.withCredentials(context.Background(), credRemote())
	if err != nil || r.Username != "bot" || r.Password != "pat1" {
		t.Fatalf("first resolve = %q/%q, %v", r.Username, r.Password, err)
	}
	secrets.set(map[string]string{"username": "bot", "password": "pat2"}, nil)
	if r, _ = e.withCredentials(context.Background(), credRemote()); r.Password != "pat1" || secrets.reads != 1 {
		t.Errorf("within TTL: password=%q reads=%d, want cached pat1 and one read", r.Password, secrets.reads)
	}
	now = now.Add(credentialsTTL)
	if r, _ = e.withCredentials(context.Background(), credRemote()); r.Password != "pat2" {
		t.Errorf("after TTL: password=%q, want rotated pat2", r.Password)
	}
}

func TestWithCredentialsKeepsLastGoodOnVaultError(t *testing.T) {
	secrets := &fakeSecrets{fields: map[string]string{"username": "bot", "password": "pat"}}
	e := &Engine{}
	e.SetSecretReader(secrets)
	now := time.Unix(1_700_000_000, 0)
	e.creds.now = func() time.Time { return now }
	if _, err := e.withCredentials(context.Background(), credRemote()); err != nil {
		t.Fatal(err)
	}
	secrets.set(nil, errors.New("vault sealed"))
	now = now.Add(2 * credentialsTTL)
	r, err := e.withCredentials(context.Background(), credRemote())
	if err != nil || r.Password != "pat" {
		t.Errorf("vault down: %q, %v; want last good credentials", r.Password, err)
	}
}

func TestWithCredentialsErrors(t *testing.T) {
	var pe *ProxyError
	plain := credRemote()
	plain.VaultCredentialsPath = ""
	if r, err := (&Engine{}).withCredentials(context.Background(), plain); err != nil || r.Username != "" {
		t.Errorf("no path should be a no-op: %v", err)
	}
	if _, err := (&Engine{}).withCredentials(context.Background(), credRemote()); !errors.As(err, &pe) || pe.Status != http.StatusBadGateway {
		t.Errorf("no Vault configured: %v", err)
	}

	e := &Engine{}
	e.SetSecretReader(&fakeSecrets{err: errors.New("permission denied")})
	if _, err := e.withCredentials(context.Background(), credRemote()); !errors.As(err, &pe) || pe.Status != http.StatusBadGateway {
		t.Errorf("vault error with nothing cached: %v", err)
	}

	e = &Engine{}
	e.SetSecretReader(&fakeSecrets{fields: map[string]string{"username": "bot"}})
	if _, err := e.withCredentials(context.Background(), credRemote()); err == nil {
		t.Error("secret without a password should fail")
	}
}

// registry mimics Docker Hub: manifests need a bearer token, the token
// endpoint only issues "authed" for the right basic credentials, and either
// side can be switched to 429.
type registry struct {
	*httptest.Server
	manifest429 atomic.Bool
	token429    atomic.Bool
	tokenAuths  atomic.Int64
	manifestGET atomic.Int64
}

func newRegistry(t *testing.T) *registry {
	reg := &registry{}
	reg.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			if reg.token429.Load() {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			tok := "anonymous"
			if u, p, ok := r.BasicAuth(); ok && u == "bot" && p == "pat" {
				reg.tokenAuths.Add(1)
				tok = "authed"
			}
			_, _ = w.Write([]byte(`{"token":"` + tok + `","expires_in":300}`))
		case "/v2/library/alpine/manifests/latest":
			if reg.manifest429.Load() {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			if r.Header.Get("Authorization") != "Bearer authed" {
				w.Header().Set("Www-Authenticate", `Bearer realm="`+reg.URL+`/token",service="registry.docker.io",scope="repository:library/alpine:pull"`)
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

func dockerEngine(t *testing.T) *Engine {
	t.Helper()
	e := NewEngine(testDB, testCache, testEngine.store)
	e.SetSecretReader(&fakeSecrets{fields: map[string]string{"username": "bot", "password": "pat"}})
	return e
}

func dockerRemote(t *testing.T, name, baseURL string) models.Remote {
	t.Helper()
	return seed(t, models.Remote{
		Name: name, PackageType: models.PackageDocker, RepoType: models.RepoTypeRemote,
		BaseURL: baseURL, MutableTTL: 60, VaultCredentialsPath: "kv/data/dockerhub",
	})
}

func TestDockerVaultCredentialsAuthenticateTokenRequest(t *testing.T) {
	requireStack(t)
	reg := newRegistry(t)
	e := dockerEngine(t)
	r := dockerRemote(t, "eng-docker-auth", reg.URL)

	res, err := e.Fetch(context.Background(), r, alpineLatest, prov(t, models.PackageDocker))
	if err != nil {
		t.Fatalf("authenticated fetch: %v", err)
	}
	if body := readAll(t, res); body != `{"schemaVersion":2}` || res.Source != "remote" {
		t.Errorf("got %q from %s", body, res.Source)
	}
	if reg.tokenAuths.Load() != 1 {
		t.Errorf("token requests with credentials = %d, want 1", reg.tokenAuths.Load())
	}

	anon := r
	anon.Name, anon.VaultCredentialsPath = "eng-docker-anon", ""
	seed(t, anon)
	var pe *ProxyError
	if _, err := e.Fetch(context.Background(), anon, alpineLatest, prov(t, models.PackageDocker)); !errors.As(err, &pe) || pe.Status != http.StatusUnauthorized {
		t.Errorf("anonymous token must be rejected by the fake registry: %v", err)
	}
}

func TestDockerManifest429ServesCachedCopy(t *testing.T) {
	requireStack(t)
	reg := newRegistry(t)
	e := dockerEngine(t)
	r := dockerRemote(t, "eng-docker-429", reg.URL)
	p := prov(t, models.PackageDocker)

	if res, err := e.Fetch(context.Background(), r, alpineLatest, p); err != nil {
		t.Fatal(err)
	} else {
		_ = readAll(t, res)
	}

	for name, limit := range map[string]*atomic.Bool{"manifest": &reg.manifest429, "token": &reg.token429} {
		limit.Store(true)
		_ = testCache.ForgetPath(context.Background(), r.Name, alpineLatest)
		dropTokens(t, r.Name)
		res, err := e.Fetch(context.Background(), r, alpineLatest, p)
		if err != nil {
			t.Fatalf("%s 429 with a cached manifest: %v", name, err)
		}
		if body := readAll(t, res); body != `{"schemaVersion":2}` || res.Source != "cache" {
			t.Errorf("%s 429: got %q from %s, want the cached manifest", name, body, res.Source)
		}
		limit.Store(false)
	}
	if n := reg.manifestGET.Load(); n != 1 {
		t.Errorf("upstream manifest GETs = %d, want only the initial fetch", n)
	}
}

func TestDockerManifest429WithoutCacheFails(t *testing.T) {
	requireStack(t)
	reg := newRegistry(t)
	reg.manifest429.Store(true)
	r := dockerRemote(t, "eng-docker-429-cold", reg.URL)

	_, err := dockerEngine(t).Fetch(context.Background(), r, alpineLatest, prov(t, models.PackageDocker))
	var pe *ProxyError
	if !errors.As(err, &pe) || pe.Status != http.StatusTooManyRequests {
		t.Errorf("cold 429 = %v, want a 429 ProxyError", err)
	}
}
