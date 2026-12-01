package proxy

import (
	"context"
	"errors"
	"net/http"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/IUCLabs/artifactapi/pkg/models"
)

type fakeSecrets struct {
	mu     sync.Mutex
	fields map[string]string
	err    error
	reads  int
	gate   chan struct{}
}

func (f *fakeSecrets) Read(_ context.Context, path string) (map[string]string, error) {
	if f.gate != nil {
		<-f.gate
	}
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

func (f *fakeSecrets) readCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads
}

func credRemote() models.Remote {
	return models.Remote{Name: "creds", RepoType: models.RepoTypeRemote, VaultCredentialsPath: "kv/data/dockerhub"}
}

func fixedClock(e *Engine) *time.Time {
	now := time.Unix(1_700_000_000, 0)
	e.creds.now = func() time.Time { return now }
	return &now
}

func TestWithCredentialsCachesAndRefreshes(t *testing.T) {
	secrets := &fakeSecrets{fields: map[string]string{"username": "bot", "password": "pat1"}}
	e := &Engine{}
	e.SetSecretReader(secrets)
	now := fixedClock(e)

	r, err := e.withCredentials(context.Background(), credRemote())
	if err != nil || r.Username != "bot" || r.Password != "pat1" {
		t.Fatalf("first resolve = %q/%q, %v", r.Username, r.Password, err)
	}
	secrets.set(map[string]string{"username": "bot", "password": "pat2"}, nil)
	if r, _ = e.withCredentials(context.Background(), credRemote()); r.Password != "pat1" || secrets.readCount() != 1 {
		t.Errorf("within TTL: password=%q reads=%d, want cached pat1 and one read", r.Password, secrets.readCount())
	}
	*now = now.Add(credentialsTTL)
	if r, _ = e.withCredentials(context.Background(), credRemote()); r.Password != "pat2" {
		t.Errorf("after TTL: password=%q, want rotated pat2", r.Password)
	}
}

func TestWithCredentialsBacksOffWhileVaultDown(t *testing.T) {
	secrets := &fakeSecrets{fields: map[string]string{"username": "bot", "password": "pat"}}
	e := &Engine{}
	e.SetSecretReader(secrets)
	now := fixedClock(e)
	if _, err := e.withCredentials(context.Background(), credRemote()); err != nil {
		t.Fatal(err)
	}
	secrets.set(nil, errors.New("vault sealed"))
	*now = now.Add(2 * credentialsTTL)

	for i := 0; i < 20; i++ {
		r, err := e.withCredentials(context.Background(), credRemote())
		if err != nil || r.Password != "pat" {
			t.Fatalf("vault down: %q, %v; want last good credentials", r.Password, err)
		}
	}
	if n := secrets.readCount(); n != 2 {
		t.Errorf("reads after 20 calls with Vault down = %d, want 2 (initial + one retry)", n)
	}

	*now = now.Add(credentialsRetry - time.Second)
	_, _ = e.withCredentials(context.Background(), credRemote())
	if n := secrets.readCount(); n != 2 {
		t.Errorf("reads before the retry interval = %d, want 2", n)
	}
	*now = now.Add(time.Second)
	secrets.set(map[string]string{"username": "bot", "password": "pat2"}, nil)
	if r, _ := e.withCredentials(context.Background(), credRemote()); r.Password != "pat2" || secrets.readCount() != 3 {
		t.Errorf("after the retry interval: password=%q reads=%d, want pat2 and a third read", r.Password, secrets.readCount())
	}
}

func TestWithCredentialsConcurrentCallsReadOnce(t *testing.T) {
	secrets := &fakeSecrets{fields: map[string]string{"username": "bot", "password": "pat"}, gate: make(chan struct{})}
	e := &Engine{}
	e.SetSecretReader(secrets)
	now := time.Unix(1_700_000_000, 0)
	var clockReads atomic.Int64
	e.creds.now = func() time.Time { clockReads.Add(1); return now }
	e.creds.entries["kv/data/dockerhub"] = credentialEntry{username: "bot", password: "old", fetched: now.Add(-2 * credentialsTTL)}

	const n = 50
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := e.withCredentials(context.Background(), credRemote())
			if err == nil && r.Password != "pat" {
				err = errors.New("wrong password " + r.Password)
			}
			errs <- err
		}()
	}
	// Each caller checks the clock once before joining the read, plus the
	// leader's re-check inside it: all n are past the cache once this holds.
	for clockReads.Load() < n+1 {
		runtime.Gosched()
	}
	close(secrets.gate)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := secrets.readCount(); got != 1 {
		t.Errorf("Vault reads for %d concurrent calls = %d, want 1", n, got)
	}
}

func TestWithCredentialsBacksOffWithNothingCached(t *testing.T) {
	secrets := &fakeSecrets{err: errors.New("vault sealed")}
	e := &Engine{}
	e.SetSecretReader(secrets)
	now := fixedClock(e)

	for i := 0; i < 20; i++ {
		if _, err := e.withCredentials(context.Background(), credRemote()); err == nil {
			t.Fatal("vault down with nothing cached should fail")
		}
	}
	if n := secrets.readCount(); n != 1 {
		t.Errorf("reads after 20 calls with Vault down = %d, want 1", n)
	}
	*now = now.Add(credentialsRetry - time.Second)
	_, _ = e.withCredentials(context.Background(), credRemote())
	if n := secrets.readCount(); n != 1 {
		t.Errorf("reads before the retry interval = %d, want 1", n)
	}
	*now = now.Add(time.Second)
	secrets.set(map[string]string{"username": "bot", "password": "pat"}, nil)
	if r, err := e.withCredentials(context.Background(), credRemote()); err != nil || r.Password != "pat" || secrets.readCount() != 2 {
		t.Errorf("after the retry interval: password=%q err=%v reads=%d, want pat and a second read", r.Password, err, secrets.readCount())
	}
}

func TestWithCredentialsWaiterReturnsOnCancel(t *testing.T) {
	secrets := &fakeSecrets{fields: map[string]string{"username": "bot", "password": "pat"}, gate: make(chan struct{})}
	defer close(secrets.gate)
	e := &Engine{}
	e.SetSecretReader(secrets)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := e.creds.get(ctx, "kv/data/dockerhub")
		done <- err
	}()
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled caller blocked on Vault returned %v, want context.Canceled", err)
	}
}

func TestRejectedCredentialsDropsCachedSecret(t *testing.T) {
	secrets := &fakeSecrets{fields: map[string]string{"username": "bot", "password": "old"}}
	e := &Engine{}
	e.SetSecretReader(secrets)
	now := fixedClock(e)
	if _, err := e.withCredentials(context.Background(), credRemote()); err != nil {
		t.Fatal(err)
	}
	secrets.set(map[string]string{"username": "bot", "password": "new"}, nil)
	unauthorized := &ProxyError{Status: http.StatusUnauthorized, Upstream: true}

	e.rejectedCredentials(credRemote(), unauthorized)
	if r, _ := e.withCredentials(context.Background(), credRemote()); r.Password != "old" {
		t.Errorf("401 within the retry interval of a read re-read Vault: password=%q", r.Password)
	}

	*now = now.Add(credentialsRetry)
	e.rejectedCredentials(credRemote(), &ProxyError{Status: http.StatusNotFound, Upstream: true})
	e.rejectedCredentials(credRemote(), &ProxyError{Status: http.StatusUnauthorized})
	if r, _ := e.withCredentials(context.Background(), credRemote()); r.Password != "old" {
		t.Errorf("non-upstream-401 error dropped the secret: password=%q", r.Password)
	}

	e.rejectedCredentials(credRemote(), unauthorized)
	if r, _ := e.withCredentials(context.Background(), credRemote()); r.Password != "new" || secrets.readCount() != 2 {
		t.Errorf("after upstream 401: password=%q reads=%d, want re-read new", r.Password, secrets.readCount())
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

func dockerEngine(secrets SecretReader) *Engine {
	e := NewEngine(testDB, testCache, testEngine.store)
	e.SetSecretReader(secrets)
	return e
}

func goodSecrets() *fakeSecrets {
	return &fakeSecrets{fields: map[string]string{"username": "bot", "password": "pat"}}
}

func credDockerRemote(name, baseURL string, staleOnError bool) models.Remote {
	r := dockerRemote(name, baseURL, staleOnError)
	r.VaultCredentialsPath = "kv/data/dockerhub"
	return r
}

func TestDockerVaultCredentialsAuthenticateTokenRequest(t *testing.T) {
	requireStack(t)
	reg := newRegistry(t)
	reg.requireAuth.Store(true)
	e := dockerEngine(goodSecrets())
	r := seed(t, credDockerRemote("eng-docker-auth", reg.URL, false))
	p := prov(t, models.PackageDocker)

	res, err := e.Fetch(context.Background(), r, alpineLatest, p)
	if err != nil {
		t.Fatalf("authenticated fetch: %v", err)
	}
	if body := readAll(t, res); body != `{"schemaVersion":2}` || res.Source != "remote" {
		t.Errorf("got %q from %s", body, res.Source)
	}
	if reg.tokenAuths.Load() != 1 {
		t.Errorf("token requests with credentials = %d, want 1", reg.tokenAuths.Load())
	}

	anon := seed(t, dockerRemote("eng-docker-anon", reg.URL, false))
	var pe *ProxyError
	if _, err := e.Fetch(context.Background(), anon, alpineLatest, p); !errors.As(err, &pe) || pe.Status != http.StatusUnauthorized {
		t.Errorf("anonymous token must be rejected by the fake registry: %v", err)
	}
}

func TestDockerBearerTokenCacheIsPerUsername(t *testing.T) {
	requireStack(t)
	reg := newRegistry(t)
	e := dockerEngine(goodSecrets())
	r := seed(t, dockerRemote("eng-docker-token-key", reg.URL, false))
	p := prov(t, models.PackageDocker)

	res, err := e.Fetch(context.Background(), r, alpineLatest, p)
	if err != nil {
		t.Fatalf("anonymous fetch: %v", err)
	}
	_ = readAll(t, res)

	reg.requireAuth.Store(true)
	_ = testCache.ForgetPath(context.Background(), r.Name, alpineLatest)
	r.VaultCredentialsPath = "kv/data/dockerhub"
	res, err = e.Fetch(context.Background(), r, alpineLatest, p)
	if err != nil {
		t.Fatalf("fetch after enabling credentials reused the anonymous token: %v", err)
	}
	if res.Source != "remote" || reg.tokenAuths.Load() != 1 {
		t.Errorf("source=%s authed token requests=%d, want a fresh authed token", res.Source, reg.tokenAuths.Load())
	}
	_ = readAll(t, res)
}

func TestDockerVaultFailureServesStaleOnlyWithStaleOnError(t *testing.T) {
	requireStack(t)
	for _, staleOnError := range []bool{true, false} {
		reg := newRegistry(t)
		name := "eng-docker-vault-down-off"
		if staleOnError {
			name = "eng-docker-vault-down-on"
		}
		r := seed(t, credDockerRemote(name, reg.URL, staleOnError))
		p := prov(t, models.PackageDocker)
		warmManifest(t, dockerEngine(goodSecrets()), r)

		res, err := dockerEngine(&fakeSecrets{err: errors.New("vault sealed")}).Fetch(context.Background(), r, alpineLatest, p)
		if !staleOnError {
			var pe *ProxyError
			if !errors.As(err, &pe) || pe.Status != http.StatusBadGateway {
				t.Errorf("Vault down without stale_on_error = %v, want a 502 ProxyError", err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("Vault down with stale_on_error: %v", err)
		}
		if body := readAll(t, res); body != `{"schemaVersion":2}` || res.Source != "cache" {
			t.Errorf("got %q from %s, want the cached manifest", body, res.Source)
		}
		if fresh, _ := testCache.CheckTTL(context.Background(), r.Name, alpineLatest); !fresh {
			t.Error("serving stale on a Vault failure should re-arm the TTL")
		}
	}
}

func TestDockerUpstream401RereadsRotatedSecret(t *testing.T) {
	requireStack(t)
	reg := newRegistry(t)
	reg.requireAuth.Store(true)
	secrets := &fakeSecrets{fields: map[string]string{"username": "bot", "password": "revoked"}}
	e := dockerEngine(secrets)
	now := fixedClock(e)
	r := seed(t, credDockerRemote("eng-docker-rotated", reg.URL, false))
	p := prov(t, models.PackageDocker)

	var pe *ProxyError
	if _, err := e.Fetch(context.Background(), r, alpineLatest, p); !errors.As(err, &pe) || pe.Status != http.StatusUnauthorized {
		t.Fatalf("revoked credentials: %v, want upstream 401", err)
	}
	secrets.set(map[string]string{"username": "bot", "password": "pat"}, nil)
	*now = now.Add(credentialsRetry)
	if _, err := e.Fetch(context.Background(), r, alpineLatest, p); !errors.As(err, &pe) || pe.Status != http.StatusUnauthorized {
		t.Fatalf("first 401 after the retry interval: %v, want upstream 401", err)
	}
	res, err := e.Fetch(context.Background(), r, alpineLatest, p)
	if err != nil {
		t.Fatalf("fetch after rotation still used the rejected secret: %v", err)
	}
	if body := readAll(t, res); body != `{"schemaVersion":2}` || reg.tokenAuths.Load() != 1 {
		t.Errorf("got %q with %d authed tokens, want the manifest via a fresh token", body, reg.tokenAuths.Load())
	}
}
